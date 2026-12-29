// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo && !wago_target_tinygo

package riscv64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	enc "github.com/wago-org/wago/src/core/encoder/riscv64"
	"github.com/wago-org/wago/src/core/runtime/abi"
	native "github.com/wago-org/wago/src/core/runtime/riscv64"
)

// Exact declared limits remain metadata. Execution uses the shared finite
// memory64 reservation ceiling; oversized valid maxima may fail later growth.
func admitMemoryType(t wasm.MemType, production, public bool) error {
	if buildfeatures.Memory64 == 0 && t.Limits.Addr64 {
		return unsupported("memory64 is disabled in this build")
	}
	maxPages := uint64(native.MaxMemoryPages)
	maxDeclared := uint64(65536)
	if production {
		maxPages = 65536
	}
	if t.EffectivePageSizeLog2() == 0 {
		maxPages, maxDeclared = uint64(^uint32(0)), uint64(^uint32(0))
	} else if buildfeatures.Memory64 != 0 && t.Limits.Addr64 && production && public {
		maxPages, maxDeclared = 65535, 1<<48
	}
	if t.Shared && (!production || !public || t.Limits.Addr64 || !t.Limits.HasMax) || t.Limits.Addr64 && !(production && public) || t.Limits.Min > maxPages || t.Limits.HasMax && (t.Limits.Max < t.Limits.Min || t.Limits.Max > maxDeclared) {
		return unsupported("shared/memory64/initial memory bound")
	}
	return nil
}

// Globals are a pointer directory of aliased cells, never inline values. I32
// writes replace the complete numeric cell with a zero-normalized carrier.
func (f *integerEmitter) productionGlobal(index uint32, wide, store bool) {
	f.productionGlobalCell(index)
	if store {
		if !wide {
			f.NormalizeI32(5)
		}
		f.a.Sd(enc.X5, enc.X28, 0)
	} else if wide {
		f.a.Ld(enc.X5, enc.X28, 0)
	} else {
		f.a.Lwu(enc.X5, enc.X28, 0)
	}
}

// productionGlobalCell leaves the selected cell address in X28. Scratch1 is
// reserved, so forming a large offset preserves both words of a vector store.
func (f *integerEmitter) productionGlobalCell(index uint32) {
	f.a.Ld(enc.X28, enc.X25, -abi.GlobalsPtrOffset)
	offset := int64(index) * 8
	if offset > 2047 {
		f.a.Constant64(enc.Scratch1, offset)
		f.a.Add(enc.X28, enc.X28, enc.Scratch1)
		offset = 0
	}
	f.a.Ld(enc.X28, enc.X28, int32(offset))
}

// A directory row names the actual JobMemory, so aliased indices observe growth
// immediately through authoritative basedata rather than stale directory caches.
// X25 remains the execution home. Index zero also works without a directory.
func (f *integerEmitter) productionMemoryBaseAt(index uint32, out enc.Reg) {
	if index == 0 && !f.mode.threadedMemory {
		f.a.Addi(out, enc.X25, 0)
		return
	}
	f.productionMemoryDirectoryAt(index, out)
	f.a.Ld(out, out, abi.MemoryDirBaseOffset)
}

func (f *integerEmitter) productionMemoryDirectoryAt(index uint32, out enc.Reg) {
	f.a.Ld(out, enc.X25, -abi.MemoryDirPtrOffset)
	offset := int64(index) * abi.MemoryDirEntryBytes
	if offset <= 2047 {
		f.a.Addi(out, out, int32(offset))
	} else {
		f.a.Constant64(enc.Scratch1, offset)
		f.a.Add(out, out, enc.Scratch1)
	}
}

func (f *integerEmitter) productionMemorySizeAt(index uint32, out enc.Reg) {
	f.productionMemoryBaseAt(index, out)
	f.a.Ld(out, out, -abi.ActualLinMemByteSize64Offset)
}

// Stable reservations are already mapped. All guards precede cache publication;
// a zero delta bypasses quotas, matching the existing targets. Reload addresses
// after long branches, whose veneers consume Scratch1.
func (f *integerEmitter) productionMemorySizeGrowAt(index uint32, grow bool) {
	f.productionMemorySizeGrowTypedAt(index, grow, false, 16)
}
func (f *integerEmitter) productionMemorySizeGrowTypedAt(index uint32, grow, address64 bool, pageLog uint8) {
	address64 = buildfeatures.Memory64 != 0 && address64
	if f.mode.threadedMemory && index == 0 {
		if grow {
			// A dynamic zero delta is a size query, not a growth attempt. Read the
			// authoritative shared backing with acquire ordering and bypass the
			// helper's quota and serialization path. RISC-V has no load-acquire
			// instruction before Zalasr, so use an acquire LR on the aligned size
			// word. The supported threaded profile has exactly memory32 index zero.
			nonzero := f.a.BranchLong(enc.NE, enc.X5, enc.Zero)
			f.productionMemoryBaseAt(index, enc.X28)
			f.a.Addi(enc.X28, enc.X28, -abi.ActualLinMemByteSize64Offset)
			f.a.LrD(enc.X5, enc.X28, enc.AtomicAcquire)
			if pageLog != 0 {
				f.a.Srli(enc.X5, enc.X5, pageLog)
			}
			done := f.Jump()
			f.patchBulk(nonzero)
			f.restoreCallTransport()
			f.a.Sd(enc.X5, enc.X10, 0)
			f.calls = append(f.calls, directCall{site: f.a.JumpLong(true), atomicHelper: shared.AtomicWaitDispatchBit | shared.AtomicHelperMemoryGrow})
			f.restoreCallTransport()
			f.a.Lwu(enc.X5, enc.X13, 0)
			f.patchBulk(done)
		} else {
			// Shared memory.size requires acquire ordering so subsequent accesses
			// observe any growth published by another agent.
			f.productionMemoryBaseAt(index, enc.X28)
			f.a.Addi(enc.X28, enc.X28, -abi.ActualLinMemByteSize64Offset)
			f.a.LrD(enc.X5, enc.X28, enc.AtomicAcquire)
			if pageLog != 0 {
				f.a.Srli(enc.X5, enc.X5, pageLog)
			}
		}
		return
	}
	f.productionMemoryBaseAt(index, enc.X28)
	f.a.Lwu(enc.X6, enc.X28, -abi.LinMemCurrentPagesOffset)
	if !grow {
		f.Move(5, 6, address64)
		return
	}
	zero := f.a.BranchLong(enc.EQ, enc.X5, enc.Zero)
	f.a.Add(enc.X7, enc.X5, enc.X6)
	carry := -1
	if address64 {
		carry = f.a.BranchLong(enc.LTU, enc.X7, enc.X5)
	}
	f.a.Lwu(enc.X29, enc.X28, -abi.LinMemMaxPagesOffset)
	failMax := f.a.BranchLong(enc.LTU, enc.X29, enc.X7)
	f.a.Ld(enc.X28, enc.X25, -abi.MemoryDirPtrOffset)
	noDir := f.a.BranchLong(enc.EQ, enc.X28, enc.Zero)
	f.productionMemoryDirectoryAt(index, enc.X28)
	f.a.Lwu(enc.X29, enc.X28, abi.MemoryDirPolicyMaxPagesOffset)
	noPolicy := f.a.BranchLong(enc.EQ, enc.X29, enc.Zero)
	failPolicy := f.a.BranchLong(enc.LTU, enc.X29, enc.X7)
	f.patchBulk(noDir, noPolicy)
	f.productionMemoryBaseAt(index, enc.X28)
	f.a.Sw(enc.X7, enc.X28, -abi.LinMemCurrentPagesOffset)
	if pageLog != 0 {
		f.a.Slli(enc.X29, enc.X7, pageLog)
	} else {
		f.a.Addi(enc.X29, enc.X7, 0)
	}
	f.a.Sd(enc.X29, enc.X28, -abi.ActualLinMemByteSize64Offset)
	f.a.Sw(enc.X29, enc.X28, -abi.LinMemLegacyBytesOffset)
	// Update the selected row too; other aliases read their shared basedata.
	f.a.Ld(enc.X28, enc.X25, -abi.MemoryDirPtrOffset)
	noPublishDir := f.a.BranchLong(enc.EQ, enc.X28, enc.Zero)
	f.productionMemoryDirectoryAt(index, enc.X28)
	f.a.Sd(enc.X29, enc.X28, abi.MemoryDirCurrentBytesOffset)
	f.a.Sw(enc.X7, enc.X28, abi.MemoryDirCurrentPagesOffset)
	f.patchBulk(noPublishDir, zero)
	f.Move(5, 6, address64)
	end := f.Jump()
	f.patchBulk(failMax, failPolicy)
	if carry >= 0 {
		f.patchBulk(carry)
	}
	f.Constant(5, -1, address64)
	f.patchBulk(end)
}

// Passive descriptors are {ptr u64, len u32, pad u32}. Only the length is
// mutable; data.drop must preserve neighboring descriptors and the pad word.
func (f *integerEmitter) productionDataAddress(offset int32, out enc.Reg) {
	f.a.Ld(out, enc.X25, -abi.PassiveDataPtrOffset)
	if offset <= 2047 {
		f.a.Addi(out, out, offset)
	} else {
		f.a.Constant64(enc.Scratch1, int64(offset))
		f.a.Add(out, out, enc.Scratch1)
	}
}
