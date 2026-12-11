// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

type memLoadCacheEntry struct {
	endPC  uint32
	key    uint32 // local index or global index | memLoadCacheGlobalBit
	disp   int32
	reg    Reg
	size   uint8
	signed bool
	wide   bool
}

const memLoadCacheGlobalBit = uint32(1 << 30)

func (f *fn) clearMemLoadCache() {
	f.memLoadCache = [4]memLoadCacheEntry{}
}

func (f *fn) invalidateMemLoadKey(key uint32) {
	for i := range f.memLoadCache {
		if f.memLoadCache[i].endPC != 0 && f.memLoadCache[i].key == key {
			f.memLoadCache[i].endPC = 0
		}
	}
}

func (f *fn) recordMemLoadCache(key uint32, disp int32, size uint8, signed, wide bool, reg Reg) {
	if !f.opt(optStoreLoadFwd) || f.moduleEH || f.threadedMemory0 || f.memoryAddr64(0) || len(f.customInstructions) != 0 {
		return
	}
	if reg == SP || reg == X16 || reg == X17 || reg == ZR {
		return
	}
	// Replace any existing entry for the exact same (key, disp) or overwrite next slot.
	for i := range f.memLoadCache {
		e := &f.memLoadCache[i]
		if e.endPC != 0 && e.key == key && e.disp == disp && e.size == size && e.signed == signed && e.wide == wide {
			e.endPC = uint32(f.a.Len())
			e.reg = reg
			return
		}
	}
	f.memLoadCache[f.memLoadCacheNext&3] = memLoadCacheEntry{
		endPC:  uint32(f.a.Len()),
		key:    key,
		disp:   disp,
		reg:    reg,
		size:   size,
		signed: signed,
		wide:   wide,
	}
	f.memLoadCacheNext++
}

func (f *fn) lookupMemLoadCache(key uint32, disp int32, size uint8, signed, wide bool) (Reg, bool) {
	if !f.opt(optStoreLoadFwd) || f.moduleEH || f.threadedMemory0 || f.memoryAddr64(0) || len(f.customInstructions) != 0 {
		return regNone, false
	}
	for i := range f.memLoadCache {
		e := &f.memLoadCache[i]
		if e.endPC == 0 || e.key != key || e.disp != disp || e.size != size || e.signed != signed || e.wide != wide {
			continue
		}
		if f.verifyMemLoadCacheEntry(e.endPC, e.reg) {
			return e.reg, true
		}
		e.endPC = 0
	}
	return regNone, false
}

func (f *fn) verifyMemLoadCacheEntry(startPC uint32, source Reg) bool {
	start, end := int(startPC), f.a.Len()
	if end < start || end-start > 256 {
		return false
	}
	for pc := start; pc < end; pc += 4 {
		writes, ok := memLoadCacheWord(rdWord(f.a.B, pc))
		if !ok || writes&(uint32(1)<<source|uint32(1)<<linMemReg) != 0 {
			return false
		}
	}
	return true
}

// memLoadCacheWord verifies that an intervening AArch64 instruction cannot
// store to linear memory, branch, call, or clobber unknown GP registers.
func memLoadCacheWord(w uint32) (uint32, bool) {
	// Scalar unsigned-offset loads (any base) and stores ONLY to SP (frame).
	if w&0x3b000000 == 0x39000000 && w&(1<<26) == 0 {
		opc := (w >> 22) & 3
		if opc != 0 { // LDR / LDRS
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		return 0, (w>>5)&31 == 31 // SP frame store cannot alias linear memory
	}
	// FP/SIMD unsigned-offset loads (any base) and SP frame stores don't write GP or linear memory.
	if w&0x3b000000 == 0x39000000 && w&(1<<26) != 0 {
		if w&(1<<22) != 0 {
			return 0, true
		}
		return 0, (w>>5)&31 == 31
	}
	// Register-offset loads (e.g. LDRB/LDRH/LDR [X26, Xm]): cannot store to memory.
	if w&0x3b200c00 == 0x38200800 {
		opc := (w >> 22) & 3
		if opc != 0 {
			if w&(1<<26) == 0 {
				return (uint32(1) << (w & 31)) & 0x7fffffff, true
			}
			return 0, true
		}
		return 0, false
	}
	// Unscaled LDUR loads (no stores!).
	if w&0x3b200c00 == 0x38000000 && (w>>22)&3 != 0 {
		if w&(1<<26) == 0 {
			return (uint32(1) << (w & 31)) & 0x7fffffff, true
		}
		return 0, true
	}
	// Scalar FP arithmetic/compare/select never writes GP or linear memory.
	if rd, ok := scalarLoopFloatWord(w); ok {
		if rd == regNone {
			return 0, true
		}
		return (uint32(1) << rd) & 0x7fffffff, true
	}
	x, ok := guardedIntegerWord(w)
	return x.writes, ok
}
