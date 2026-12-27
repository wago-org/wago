// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

import "github.com/wago-org/wago/internal/buildfeatures"

func classifyExprOpAfterOpcodeWithModuleFeatures(r *reader, op byte, imm *InstructionImmediate, m *Module, multiMemory bool) (directOpKind, error) {
	return classifyExprOpAfterOpcodeWithWidths(r, op, imm, moduleMemargWidths(m), multiMemory)
}

func skipResultTypeBytes(r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	for i := uint32(0); i < n; i++ {
		if err := skipValTypeBytes(r); err != nil {
			return err
		}
	}
	return nil
}

func skipValTypeBytes(r *reader) error {
	_, err := decodeValType(r)
	return err
}

func skipRefHeapTypeBytes(r *reader) error {
	_, _, err := decodeRefHeapType(r)
	return err
}

func skipCatchVecBytes(r *reader) error {
	n, err := r.u32()
	if err != nil {
		return err
	}
	for i := uint32(0); i < n; i++ {
		kind, err := r.byte()
		if err != nil {
			return err
		}
		switch CatchKind(kind) {
		case CatchTag, CatchRef:
			if _, err := r.u32(); err != nil {
				return err
			}
			if _, err := r.u32(); err != nil {
				return err
			}
		case CatchAll, CatchAllRef:
			if _, err := r.u32(); err != nil {
				return err
			}
		default:
			return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
		}
	}
	return nil
}

func classifyFBBytes(r *reader, imm *InstructionImmediate) error {
	sub, err := r.u32()
	imm.Prefix, imm.Subopcode = 0xfb, sub
	if err != nil {
		return err
	}
	if k, ok := lookupPrefixKind(fbNoImm[:], sub); ok {
		imm.Kind = k
		return nil
	}
	switch sub {
	case 0xb0, 0xb1, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7:
		imm.Kind = fbStringArrayKind(sub)
		return nil
	case 0, 1, 6, 7, 11, 12, 13, 14, 16, 32, 33, 34, 0x82:
		imm.Kind = fbOneIndexKind(sub)
		imm.Index, err = r.u32()
		return err
	case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
		imm.Kind = fbTwoIndexKind(sub)
		if imm.Index, err = r.u32(); err != nil {
			return err
		}
		imm.Index2, err = r.u32()
		return err
	case 20, 21:
		imm.Kind = InstrRefTest
		imm.HeapType, err = decodeHeapType(r)
		imm.HasHeapType = err == nil
		return err
	case 22, 23:
		imm.Kind = InstrRefCast
		imm.Cast.SourceNullable, imm.HeapType, err = decodeRefHeapType(r)
		imm.HasHeapType = err == nil
		return err
	case 24, 25:
		if sub == 24 {
			imm.Kind = InstrBrOnCast
		} else {
			imm.Kind = InstrBrOnCastFail
		}
		if imm.Cast, err = decodeCastOp(r); err != nil {
			return err
		}
		if imm.Index, err = r.u32(); err != nil {
			return err
		}
		if imm.HeapType, err = decodeHeapType(r); err != nil {
			return err
		}
		imm.HasHeapType = true
		imm.HeapType2, err = decodeHeapType(r)
		imm.HasHeapType2 = err == nil
		return err
	case 35, 36:
		imm.Kind = InstrRefCastDescEq
		return skipRefHeapTypeBytes(r)
	default:
		return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
	}
}

func fbOneIndexKind(sub uint32) InstrKind {
	switch sub {
	case 0:
		return InstrStructNew
	case 1:
		return InstrStructNewDefault
	case 6:
		return InstrArrayNew
	case 7:
		return InstrArrayNewDefault
	case 11:
		return InstrArrayGet
	case 12:
		return InstrArrayGetS
	case 13:
		return InstrArrayGetU
	case 14:
		return InstrArraySet
	case 16:
		return InstrArrayFill
	case 32:
		return InstrStructNewDesc
	case 33:
		return InstrStructNewDefaultDesc
	case 34:
		return InstrRefGetDesc
	case 0x82:
		return InstrStringConst
	default:
		return InstrInvalid
	}
}

func fbTwoIndexKind(sub uint32) InstrKind {
	switch sub {
	case 2:
		return InstrStructGet
	case 3:
		return InstrStructGetS
	case 4:
		return InstrStructGetU
	case 5:
		return InstrStructSet
	case 8:
		return InstrArrayNewFixed
	case 9:
		return InstrArrayNewData
	case 10:
		return InstrArrayNewElem
	case 17:
		return InstrArrayCopy
	case 18:
		return InstrArrayInitData
	case 19:
		return InstrArrayInitElem
	default:
		return InstrInvalid
	}
}

func fbStringArrayKind(sub uint32) InstrKind {
	switch sub {
	case 0xb0:
		return InstrStringNewUtf8Array
	case 0xb1:
		return InstrStringNewWtf16Array
	case 0xb2:
		return InstrStringEncodeUtf8Array
	case 0xb3:
		return InstrStringEncodeWtf16Array
	case 0xb4:
		return InstrStringNewLossyUtf8Array
	case 0xb5:
		return InstrStringNewWtf8Array
	case 0xb6:
		return InstrStringEncodeLossyUtf8Array
	case 0xb7:
		return InstrStringEncodeWtf8Array
	default:
		return InstrInvalid
	}
}

func skipHeapTypeBytes(r *reader) error {
	_, err := decodeHeapType(r)
	return err
}

func classifyFDBytes(r *reader, imm *InstructionImmediate, widths memargWidths) error {
	sub, err := r.u32()
	imm.Prefix, imm.Subopcode = 0xfd, sub
	if err != nil {
		return err
	}
	if buildfeatures.RelaxedSIMD == 0 && sub >= firstRelaxedSIMDSubopcode && sub-firstRelaxedSIMDSubopcode < uint32(len(fdRelaxedNoImm)) {
		return disabledInstruction("relaxed-simd", r.off())
	}
	if sub == 12 || sub == 13 {
		_, err := r.bytes(16)
		if err != nil {
			return err
		}
		return nil
	}
	if k, ok := lookupSIMDNoImmediate(sub); ok {
		imm.Kind = k
		return nil
	}
	if k, ok := lookupPrefixKind(fdMem[:], sub); ok {
		imm.Kind = k
		imm.TouchesMemory = true
		if err = classifyMemArgBytes(r, imm, widths); err != nil {
			return err
		}
		if sub >= 84 && sub <= 91 {
			_, err := r.byte()
			return err
		}
		return nil
	}
	if k, ok := lookupPrefixKind(fdLane[:], sub); ok {
		imm.Kind = k
		_, err := r.byte()
		return err
	}
	return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
}

func classifyFEBytes(r *reader, imm *InstructionImmediate, widths memargWidths) error {
	sub, err := r.u32()
	imm.Prefix, imm.Subopcode = 0xfe, sub
	if err != nil {
		return err
	}
	if sub == 0x03 {
		b, err := r.byte()
		if err != nil {
			return err
		}
		if b != 0 {
			return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off() - 1}
		}
		imm.Kind = InstrAtomicFence
		return nil
	}
	if sub >= 0x5c && sub <= 0x5e {
		if _, err := decodeAtomicOrder(r); err != nil {
			return err
		}
		if imm.Index, err = r.u32(); err != nil {
			return err
		}
		if imm.Index2, err = r.u32(); err != nil {
			return err
		}
		switch sub {
		case 0x5c:
			imm.Kind = InstrStructAtomicGet
		case 0x5d:
			imm.Kind = InstrStructAtomicGetS
		case 0x5e:
			imm.Kind = InstrStructAtomicGetU
		}
		return nil
	}
	if k, ok := lookupPrefixKind(feMem[:], sub); ok {
		imm.Kind = k
		imm.TouchesMemory = true
		return classifyMemArgBytes(r, imm, widths)
	}
	if sub >= 30 && sub <= 71 {
		imm.Kind = InstrAtomicRmw
		imm.TouchesMemory = true
		return classifyMemArgBytes(r, imm, widths)
	}
	if sub >= 72 && sub <= 78 {
		imm.Kind = InstrAtomicCmpxchg
		imm.TouchesMemory = true
		return classifyMemArgBytes(r, imm, widths)
	}
	return &DecodeError{Code: ErrInvalidInstruction, Offset: r.off()}
}
