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
