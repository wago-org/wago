// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

func (v *funcValidator) stepBulkMemoryInstruction(in *Instruction) error {
	switch in.Kind {
	case InstrMemoryInit:
		if err := v.checkDataIndex(in.Index, "memory.init"); err != nil {
			return err
		}
		addr, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index2))}, 0)
		if err != nil {
			return err
		}
		if err := v.popExpect(I32); err != nil { // length in data segment bytes
			return err
		}
		if err := v.popExpect(I32); err != nil { // source offset in data segment
			return err
		}
		return v.popExpect(addr) // destination
	case InstrMemoryCopy:
		addrDst, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index))}, 0)
		if err != nil {
			return err
		}
		addrSrc, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index2))}, 0)
		if err != nil {
			return err
		}
		if err := v.popExpect(minAddrType(addrDst, addrSrc)); err != nil { // length
			return err
		}
		if err := v.popExpect(addrSrc); err != nil {
			return err
		}
		return v.popExpect(addrDst)
	case InstrMemoryFill:
		addr, err := v.checkMemArg(MemArg{Mem: ptr(MemIdx(in.Index))}, 0)
		if err != nil {
			return err
		}
		if err := v.popExpect(addr); err != nil { // length
			return err
		}
		if err := v.popExpect(I32); err != nil { // byte value
			return err
		}
		return v.popExpect(addr) // destination
	case InstrDataDrop:
		return v.checkDataIndex(in.Index, "data.drop")
	}
	return nil
}

func minAddrType(a, b ValType) ValType {
	if equalValType(a, I32) || equalValType(b, I32) {
		return I32
	}
	return I64
}
