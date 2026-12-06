// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors


package wasm

// IsCoreAtomicInstructionKind reports whether kind belongs to the core threads
// proposal's linear-memory atomic instruction family. GC struct atomics share
// the binary prefix but deliberately remain behind their own feature boundary.
func IsCoreAtomicInstructionKind(kind InstrKind) bool {
	switch kind {
	case InstrMemoryAtomicNotify, InstrMemoryAtomicWait32, InstrMemoryAtomicWait64,
		InstrAtomicFence,
		InstrI32AtomicLoad, InstrI64AtomicLoad, InstrI32AtomicLoad8U,
		InstrI32AtomicLoad16U, InstrI64AtomicLoad8U, InstrI64AtomicLoad16U,
		InstrI64AtomicLoad32U,
		InstrI32AtomicStore, InstrI64AtomicStore, InstrI32AtomicStore8,
		InstrI32AtomicStore16, InstrI64AtomicStore8, InstrI64AtomicStore16,
		InstrI64AtomicStore32,
		InstrAtomicRmw, InstrAtomicCmpxchg:
		return true
	default:
		return false
	}
}
