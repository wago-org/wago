// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

// The proof covers plain i32 pairs, with no intervening atomic access.
// Only the immediately following identical pure address and full-width ordinary
// load may reuse this store's value. The real store and its bounds check remain.
// No intervening access, synchronization, callback, local write or trap is
// skipped. In the relaxed model this load may read its own preceding write;
// there is no intervening synchronization to order another write between them.
func (f *fn) inspectIndexedStoredLoad(source *wasm.Reader, memoryIndex uint32, off uint64, size int, typ machineType) (int, bool) {
	if len(f.customInstructions) != 0 || size != 4 || typ != mtI32 {
		return 0, false
	}
	if memoryIndex == 0 {
		if !f.sharedStoreForward {
			return 0, false
		}
	} else {
		// Preserve the established ordering of mixed shared/private accesses.
		if f.threadedMemory0 || !f.storeForwardOK || profileEnabled && f.stats != nil && f.stats.RecordSources {
			return 0, false
		}
		memory, ok := f.memoryType(memoryIndex)
		if !ok || memory.Shared || memory.Limits.Addr64 {
			return 0, false
		}
	}
	end, op := f.inspectRepeatedStoredLoad(source, f.s.back(), memoryIndex, off, size)
	return end, op != 0
}

// The two addresses have the same width, pure expression, memory, and offset.
// The store's successful bounds check also covers the immediately following load.
func (f *fn) inspectRepeatedStoredLoad(source *wasm.Reader, address *elem, memoryIndex uint32, off uint64, size int) (int, byte) {
	r := *source
	start, budget := r.Offset(), 32
	if !f.matchRepeatedAddress(&r, address, f.memoryAddr64(memoryIndex), &budget) || r.Offset()-start > 256 {
		return 0, 0
	}
	op, err := r.Byte()
	if err != nil || !(size == 4 && op == 0x28 ||
		size == 1 && (op == 0x2c || op == 0x2d) ||
		size == 2 && (op == 0x2e || op == 0x2f)) {
		return 0, 0
	}
	index, offset, err := f.readMemArg(&r)
	if err != nil || index != memoryIndex || offset != off {
		return 0, 0
	}
	return r.Offset(), op
}

// If the reload preserves the full value and the next add cancels its bias,
// keep the original base for the forwarded result. Only the store needs the
// biased register.
func (f *fn) forwardUnbiasedStore(source *wasm.Reader, value *elem, loadEnd int) (stored, forwarded Reg, end int) {
	base, constant, bias := f.splitConstantBias(value)
	if constant == nil || !base.isDeferred() || bias == 0 || bias < -4095 || bias > 4095 {
		return regNone, regNone, loadEnd
	}
	r := *source
	if err := r.JumpTo(loadEnd); err != nil {
		return regNone, regNone, loadEnd
	}
	if op, err := r.Byte(); err != nil || op != 0x41 {
		return regNone, regNone, loadEnd
	}
	if inverse, err := r.I32(); err != nil || int64(inverse) != -bias {
		return regNone, regNone, loadEnd
	}
	if op, err := r.Byte(); err != nil || op != 0x6a {
		return regNone, regNone, loadEnd
	}

	forwarded = f.materialize(base)
	f.pinned = f.pinned.add(forwarded)
	stored = f.allocReg(maskOf(forwarded))
	f.addDisp(stored, forwarded, int32(bias), false)
	f.erase(value)
	f.erase(constant)
	f.erase(base)
	return stored, forwarded, r.Offset()
}
