// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

const maxInstructionNestingDepth = 20000

const (
	firstSignExtensionOpcode = 0xc0
	lastSignExtensionOpcode  = 0xc4
	signExtensionBuilt       = buildfeatures.SignExtensionOps / buildfeatures.SignExtensionOpsBit
	lastDirectNumericOpcode  = firstSignExtensionOpcode - 1 + signExtensionBuilt*(lastSignExtensionOpcode-firstSignExtensionOpcode+1)
)

func isSignExtensionOpcode(op byte) bool {
	return op >= firstSignExtensionOpcode && op <= lastSignExtensionOpcode
}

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

func decodeExpr(r *reader, depth int) (Expr, error) {
	return decodeExprWithMemargWidths(r, depth, fixedMemargWidths(false))
}

func decodeExprWithMemarg64(r *reader, depth int, memarg64 bool) (Expr, error) {
	return decodeExprWithMemargWidths(r, depth, fixedMemargWidths(memarg64))
}

func decodeExprWithMemargWidths(r *reader, depth int, widths memargWidths) (Expr, error) {
	if depth > maxInstructionNestingDepth {
		return Expr{}, &DecodeError{Code: ErrInstructionNestingLimitExceeded, Offset: r.off()}
	}
	var instrs []Instruction
	for {
		b, ok := r.peek()
		if !ok {
			return Expr{}, &DecodeError{Code: ErrIndexOutOfBounds, Offset: r.off()}
		}
		if b == 0x0b {
			_, _ = r.byte()
			return Expr{Instrs: instrs}, nil
		}
		inst, err := decodeInstructionWithMemargWidths(r, depth+1, widths)
		if err != nil {
			return Expr{}, err
		}
		instrs = append(instrs, inst)
	}
}

func decodeInstruction(r *reader, depth int) (Instruction, error) {
	return decodeInstructionWithMemargWidths(r, depth, fixedMemargWidths(false))
}

func decodeInstructionWithMemarg64(r *reader, depth int, memarg64 bool) (Instruction, error) {
	return decodeInstructionWithMemargWidths(r, depth, fixedMemargWidths(memarg64))
}

func decodeInstructionWithMemargWidths(r *reader, depth int, widths memargWidths) (Instruction, error) {
	if depth > maxInstructionNestingDepth {
		return Instruction{}, &DecodeError{Code: ErrInstructionNestingLimitExceeded, Offset: r.off()}
	}
	op, err := r.byte()
	if err != nil {
		return Instruction{}, err
	}
	if feature := disabledOpcodeFeature(op); feature != "" {
		return Instruction{}, disabledInstruction(feature, r.off()-1)
	}
	if spec := opcodeTable[op]; spec != 0 {
		kind := spec.kind()
		switch spec.shape() {
		case oneIndexOpcode:
			return indexInst(r, kind)
		case twoIndexOpcode:
			return twoIndexInst(r, kind)
		default:
			return Instruction{Kind: kind}, nil
		}
	}
	switch op {
	case 0x02, 0x03, 0x04:
		bt, err := decodeBlockType(r)
		if err != nil {
			return Instruction{}, err
		}
		if op == 0x04 {
			thenInstrs, elseInstrs, err := decodeIfBodies(r, depth+1, widths)
			return Instruction{Kind: InstrIf, ext: &instrExt{BlockType: bt, Then: thenInstrs, Else: elseInstrs}}, err
		}
		body, err := decodeExprWithMemargWidths(r, depth+1, widths)
		if err != nil {
			return Instruction{}, err
		}
		if op == 0x02 {
			return Instruction{Kind: InstrBlock, ext: &instrExt{BlockType: bt, Body: body}}, nil
		}
		return Instruction{Kind: InstrLoop, ext: &instrExt{BlockType: bt, Body: body}}, nil
	case 0x0e:
		labels, err := readVec(r, func(r *reader) (uint32, error) { return r.u32() })
		if err != nil {
			return Instruction{}, err
		}
		def, err := r.u32()
		if err != nil {
			return Instruction{}, err
		}
		return Instruction{Kind: InstrBrTable, Index: def, ext: &instrExt{Indices: labels}}, nil
	case 0x1c:
		vts, err := decodeResultType(r)
		return Instruction{Kind: InstrSelect, ext: &instrExt{ValTypes: vts}}, err
	case 0x1f:
		if buildfeatures.ExceptionHandling == 0 {
			return Instruction{}, disabledInstruction("exception-handling", r.off()-1)
		}
		bt, catches, err := decodeTryTableHeader(r)
		if err != nil {
			return Instruction{}, err
		}
		body, err := decodeExprWithMemargWidths(r, depth+1, widths)
		return Instruction{Kind: InstrTryTable, ext: &instrExt{BlockType: bt, Catches: catches, Body: body}}, err
	case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
		ma, err := decodeMemArgWithWidths(r, widths)
		return Instruction{Kind: memOpcodeKind[op], ext: &instrExt{MemArg: ma}}, err
	case 0x3f, 0x40:
		return decodeMemorySizeGrow(r, op, widths.multiMemory)
	case 0x41:
		x, err := r.i32()
		return Instruction{Kind: InstrI32Const, I32: x}, err
	case 0x42:
		x, err := r.i64()
		return Instruction{Kind: InstrI64Const, I64: x}, err
	case 0x43:
		x, err := r.le32()
		return Instruction{Kind: InstrF32Const, F32Bits: x}, err
	case 0x44:
		x, err := r.le64()
		return Instruction{Kind: InstrF64Const, F64Bits: x}, err
	case 0xd0:
		if !buildfeatures.ReferenceSignatures {
			return Instruction{}, disabledInstruction("reference-types", r.off()-1)
		}
		rt, err := decodeRefTypeForNull(r)
		return Instruction{Kind: InstrRefNull, ext: &instrExt{RefType: rt}}, err
	case 0xd3:
		if buildfeatures.GC == 0 {
			return Instruction{}, disabledInstruction("gc", r.off()-1)
		}
		return Instruction{Kind: InstrRefEq}, nil
	case 0xd4:
		if buildfeatures.TypedFunctionReferences == 0 {
			return Instruction{}, disabledInstruction("typed-function-references", r.off()-1)
		}
		return Instruction{Kind: InstrRefAsNonNull}, nil
	case 0xfb:
		if buildfeatures.GC == 0 {
			return Instruction{}, disabledInstruction("gc", r.off()-1)
		}
		return decodeFB(r)
	case 0xfc:
		return decodeFCWithMultiMemory(r, widths.multiMemory)
	case 0xfd:
		if buildfeatures.SIMD == 0 {
			return Instruction{}, disabledInstruction("simd", r.off()-1)
		}
		return decodeFDWithMemargWidths(r, widths)
	case 0xfe:
		if buildfeatures.Threads == 0 {
			return Instruction{}, disabledInstruction("threads", r.off()-1)
		}
		return decodeFEWithMemargWidths(r, widths)
	default:
		return Instruction{}, invalidInstructionError(op, r.off()-1)
	}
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

func decodeIfBodies(r *reader, depth int, widths memargWidths) ([]Instruction, []Instruction, error) {
	var thenBody, elseBody []Instruction
	inElse := false
	for {
		b, ok := r.peek()
		if !ok {
			return nil, nil, &DecodeError{Code: ErrIndexOutOfBounds, Offset: r.off()}
		}
		if b == 0x05 {
			if inElse {
				return nil, nil, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
			}
			_, _ = r.byte()
			inElse = true
			continue
		}
		if b == 0x0b {
			_, _ = r.byte()
			return thenBody, elseBody, nil
		}
		inst, err := decodeInstructionWithMemargWidths(r, depth+1, widths)
		if err != nil {
			return nil, nil, err
		}
		if inElse {
			elseBody = append(elseBody, inst)
		} else {
			thenBody = append(thenBody, inst)
		}
	}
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

func readReservedZeroByte(r *reader) error {
	b, err := r.byte()
	if err != nil {
		return err
	}
	if b != 0 {
		return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
	}
	return nil
}

type memargWidths struct {
	memargIndexedWidths
	multiMemory bool
	fixed64     bool // explicit width for raw walks or uniform module widths
}

func fixedMemargWidths(addr64 bool) memargWidths {
	return memargWidths{multiMemory: true, fixed64: addr64}
}

func decodeMemArgWithWidth(r *reader, memarg64 bool) (MemArg, error) {
	return decodeMemArgWithWidths(r, fixedMemargWidths(memarg64))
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

func decodeTryTableHeader(r *reader) (BlockType, []Catch, error) {
	block, err := decodeBlockType(r)
	if err != nil {
		return BlockType{}, nil, err
	}
	catches, err := readVec(r, decodeCatch)
	return block, catches, err
}

func decodeCatch(r *reader) (Catch, error) {
	b, err := r.byte()
	if err != nil {
		return Catch{}, err
	}
	switch b {
	case 0, 1:
		t, err := r.u32()
		if err != nil {
			return Catch{}, err
		}
		l, err := r.u32()
		return Catch{Kind: CatchKind(b), Tag: TagIdx(t), Label: LabelIdx(l)}, err
	case 2, 3:
		l, err := r.u32()
		return Catch{Kind: CatchKind(b), Label: LabelIdx(l)}, err
	default:
		return Catch{}, &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
	}
}
func decodeRefTypeForNull(r *reader) (RefType, error) {
	exact, ht, err := decodeRefHeapType(r)
	if err != nil {
		return RefType{}, err
	}
	return Ref(true, ht, exact), nil
}

// opcodeDescription combines an instruction kind and its immediate shape.
// Unlisted opcodes have specialized decoders or are unrecognized.
type opcodeDescription uint16

const (
	oneIndexOpcode  opcodeDescription = 1 << 14
	twoIndexOpcode  opcodeDescription = 1 << 15
	opcodeShapeMask                   = oneIndexOpcode | twoIndexOpcode
)

// Instruction kinds must fit below the immediate-shape bits.
var _ [int(oneIndexOpcode) - int(numInstrKinds)]struct{}

func (d opcodeDescription) kind() InstrKind          { return InstrKind(d &^ opcodeShapeMask) }
func (d opcodeDescription) shape() opcodeDescription { return d & opcodeShapeMask }

func immediateFreeOpcode(op byte) InstrKind {
	d := opcodeTable[op]
	if d.shape() == 0 {
		return InstrKind(d)
	}
	return InstrInvalid
}

var opcodeTable = [256]opcodeDescription{
	0x00: opcodeDescription(InstrUnreachable), 0x01: opcodeDescription(InstrNop), 0x0a: opcodeDescription(InstrThrowRef), 0x0f: opcodeDescription(InstrReturn), 0x1a: opcodeDescription(InstrDrop), 0x1b: opcodeDescription(InstrSelect), 0xd1: opcodeDescription(InstrRefIsNull),
	0x45: opcodeDescription(InstrI32Eqz), 0x46: opcodeDescription(InstrI32Eq), 0x47: opcodeDescription(InstrI32Ne), 0x48: opcodeDescription(InstrI32LtS), 0x49: opcodeDescription(InstrI32LtU), 0x4a: opcodeDescription(InstrI32GtS), 0x4b: opcodeDescription(InstrI32GtU), 0x4c: opcodeDescription(InstrI32LeS), 0x4d: opcodeDescription(InstrI32LeU), 0x4e: opcodeDescription(InstrI32GeS), 0x4f: opcodeDescription(InstrI32GeU),
	0x50: opcodeDescription(InstrI64Eqz), 0x51: opcodeDescription(InstrI64Eq), 0x52: opcodeDescription(InstrI64Ne), 0x53: opcodeDescription(InstrI64LtS), 0x54: opcodeDescription(InstrI64LtU), 0x55: opcodeDescription(InstrI64GtS), 0x56: opcodeDescription(InstrI64GtU), 0x57: opcodeDescription(InstrI64LeS), 0x58: opcodeDescription(InstrI64LeU), 0x59: opcodeDescription(InstrI64GeS), 0x5a: opcodeDescription(InstrI64GeU),
	0x5b: opcodeDescription(InstrF32Eq), 0x5c: opcodeDescription(InstrF32Ne), 0x5d: opcodeDescription(InstrF32Lt), 0x5e: opcodeDescription(InstrF32Gt), 0x5f: opcodeDescription(InstrF32Le), 0x60: opcodeDescription(InstrF32Ge), 0x61: opcodeDescription(InstrF64Eq), 0x62: opcodeDescription(InstrF64Ne), 0x63: opcodeDescription(InstrF64Lt), 0x64: opcodeDescription(InstrF64Gt), 0x65: opcodeDescription(InstrF64Le), 0x66: opcodeDescription(InstrF64Ge),
	0x67: opcodeDescription(InstrI32Clz), 0x68: opcodeDescription(InstrI32Ctz), 0x69: opcodeDescription(InstrI32Popcnt), 0x6a: opcodeDescription(InstrI32Add), 0x6b: opcodeDescription(InstrI32Sub), 0x6c: opcodeDescription(InstrI32Mul), 0x6d: opcodeDescription(InstrI32DivS), 0x6e: opcodeDescription(InstrI32DivU), 0x6f: opcodeDescription(InstrI32RemS), 0x70: opcodeDescription(InstrI32RemU), 0x71: opcodeDescription(InstrI32And), 0x72: opcodeDescription(InstrI32Or), 0x73: opcodeDescription(InstrI32Xor), 0x74: opcodeDescription(InstrI32Shl), 0x75: opcodeDescription(InstrI32ShrS), 0x76: opcodeDescription(InstrI32ShrU), 0x77: opcodeDescription(InstrI32Rotl), 0x78: opcodeDescription(InstrI32Rotr),
	0x79: opcodeDescription(InstrI64Clz), 0x7a: opcodeDescription(InstrI64Ctz), 0x7b: opcodeDescription(InstrI64Popcnt), 0x7c: opcodeDescription(InstrI64Add), 0x7d: opcodeDescription(InstrI64Sub), 0x7e: opcodeDescription(InstrI64Mul), 0x7f: opcodeDescription(InstrI64DivS), 0x80: opcodeDescription(InstrI64DivU), 0x81: opcodeDescription(InstrI64RemS), 0x82: opcodeDescription(InstrI64RemU), 0x83: opcodeDescription(InstrI64And), 0x84: opcodeDescription(InstrI64Or), 0x85: opcodeDescription(InstrI64Xor), 0x86: opcodeDescription(InstrI64Shl), 0x87: opcodeDescription(InstrI64ShrS), 0x88: opcodeDescription(InstrI64ShrU), 0x89: opcodeDescription(InstrI64Rotl), 0x8a: opcodeDescription(InstrI64Rotr),
	0x8b: opcodeDescription(InstrF32Abs), 0x8c: opcodeDescription(InstrF32Neg), 0x8d: opcodeDescription(InstrF32Ceil), 0x8e: opcodeDescription(InstrF32Floor), 0x8f: opcodeDescription(InstrF32Trunc), 0x90: opcodeDescription(InstrF32Nearest), 0x91: opcodeDescription(InstrF32Sqrt), 0x92: opcodeDescription(InstrF32Add), 0x93: opcodeDescription(InstrF32Sub), 0x94: opcodeDescription(InstrF32Mul), 0x95: opcodeDescription(InstrF32Div), 0x96: opcodeDescription(InstrF32Min), 0x97: opcodeDescription(InstrF32Max), 0x98: opcodeDescription(InstrF32Copysign),
	0x99: opcodeDescription(InstrF64Abs), 0x9a: opcodeDescription(InstrF64Neg), 0x9b: opcodeDescription(InstrF64Ceil), 0x9c: opcodeDescription(InstrF64Floor), 0x9d: opcodeDescription(InstrF64Trunc), 0x9e: opcodeDescription(InstrF64Nearest), 0x9f: opcodeDescription(InstrF64Sqrt), 0xa0: opcodeDescription(InstrF64Add), 0xa1: opcodeDescription(InstrF64Sub), 0xa2: opcodeDescription(InstrF64Mul), 0xa3: opcodeDescription(InstrF64Div), 0xa4: opcodeDescription(InstrF64Min), 0xa5: opcodeDescription(InstrF64Max), 0xa6: opcodeDescription(InstrF64Copysign),
	0xa7: opcodeDescription(InstrI32WrapI64), 0xa8: opcodeDescription(InstrI32TruncF32S), 0xa9: opcodeDescription(InstrI32TruncF32U), 0xaa: opcodeDescription(InstrI32TruncF64S), 0xab: opcodeDescription(InstrI32TruncF64U), 0xac: opcodeDescription(InstrI64ExtendI32S), 0xad: opcodeDescription(InstrI64ExtendI32U), 0xae: opcodeDescription(InstrI64TruncF32S), 0xaf: opcodeDescription(InstrI64TruncF32U), 0xb0: opcodeDescription(InstrI64TruncF64S), 0xb1: opcodeDescription(InstrI64TruncF64U), 0xb2: opcodeDescription(InstrF32ConvertI32S), 0xb3: opcodeDescription(InstrF32ConvertI32U), 0xb4: opcodeDescription(InstrF32ConvertI64S), 0xb5: opcodeDescription(InstrF32ConvertI64U), 0xb6: opcodeDescription(InstrF32DemoteF64), 0xb7: opcodeDescription(InstrF64ConvertI32S), 0xb8: opcodeDescription(InstrF64ConvertI32U), 0xb9: opcodeDescription(InstrF64ConvertI64S), 0xba: opcodeDescription(InstrF64ConvertI64U), 0xbb: opcodeDescription(InstrF64PromoteF32), 0xbc: opcodeDescription(InstrI32ReinterpretF32), 0xbd: opcodeDescription(InstrI64ReinterpretF64), 0xbe: opcodeDescription(InstrF32ReinterpretI32), 0xbf: opcodeDescription(InstrF64ReinterpretI64),
	0xc0: opcodeDescription(InstrI32Extend8S), 0xc1: opcodeDescription(InstrI32Extend16S), 0xc2: opcodeDescription(InstrI64Extend8S), 0xc3: opcodeDescription(InstrI64Extend16S), 0xc4: opcodeDescription(InstrI64Extend32S),
	0x08: opcodeDescription(InstrThrow) | oneIndexOpcode,
	0x0c: opcodeDescription(InstrBr) | oneIndexOpcode,
	0x0d: opcodeDescription(InstrBrIf) | oneIndexOpcode,
	0x10: opcodeDescription(InstrCall) | oneIndexOpcode,
	0x12: opcodeDescription(InstrReturnCall) | oneIndexOpcode,
	0x14: opcodeDescription(InstrCallRef) | oneIndexOpcode,
	0x15: opcodeDescription(InstrReturnCallRef) | oneIndexOpcode,
	0x20: opcodeDescription(InstrLocalGet) | oneIndexOpcode,
	0x21: opcodeDescription(InstrLocalSet) | oneIndexOpcode,
	0x22: opcodeDescription(InstrLocalTee) | oneIndexOpcode,
	0x23: opcodeDescription(InstrGlobalGet) | oneIndexOpcode,
	0x24: opcodeDescription(InstrGlobalSet) | oneIndexOpcode,
	0x25: opcodeDescription(InstrTableGet) | oneIndexOpcode,
	0x26: opcodeDescription(InstrTableSet) | oneIndexOpcode,
	0xd2: opcodeDescription(InstrRefFunc) | oneIndexOpcode,
	0xd5: opcodeDescription(InstrBrOnNull) | oneIndexOpcode,
	0xd6: opcodeDescription(InstrBrOnNonNull) | oneIndexOpcode,
	0x11: opcodeDescription(InstrCallIndirect) | twoIndexOpcode,
	0x13: opcodeDescription(InstrReturnCallIndirect) | twoIndexOpcode,
}

var memOpcodeKind = [256]InstrKind{0x28: InstrI32Load, 0x29: InstrI64Load, 0x2a: InstrF32Load, 0x2b: InstrF64Load, 0x2c: InstrI32Load8S, 0x2d: InstrI32Load8U, 0x2e: InstrI32Load16S, 0x2f: InstrI32Load16U, 0x30: InstrI64Load8S, 0x31: InstrI64Load8U, 0x32: InstrI64Load16S, 0x33: InstrI64Load16U, 0x34: InstrI64Load32S, 0x35: InstrI64Load32U, 0x36: InstrI32Store, 0x37: InstrI64Store, 0x38: InstrF32Store, 0x39: InstrF64Store, 0x3a: InstrI32Store8, 0x3b: InstrI32Store16, 0x3c: InstrI64Store8, 0x3d: InstrI64Store16, 0x3e: InstrI64Store32}
