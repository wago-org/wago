// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package abi exposes runtime layout constants shared by native-code emitters
// and the runtime implementation.
package abi

// FuncRefEntryKind is the native calling convention accepted by a funcref
// descriptor's code pointer. The kind is encoded in the high bits of the home
// word; the low bits remain the canonical home linear-memory pointer.
type FuncRefEntryKind uint8

const (
	FuncRefEntryInvalid FuncRefEntryKind = iota
	FuncRefEntryInternal
	FuncRefEntryLocalWrapper
	FuncRefEntryCrossInstanceWrapper
	FuncRefEntryHostThunk
)

// SyncHostCallSavedNativeSPOffset is the byte offset of the parked native stack
// pointer in the synchronous helper control frame. On amd64 it points at the
// CALL return address and the stable frame base is one word above it. On arm64
// BLR does not push LR, so the saved SP is already the stable frame base.
const (
	SyncHostCallSavedNativeSPOffset = 0
	// ARM64 hostCallStub saves LR after the callee-saved GPR/FP state. The
	// complete resumable register prefix ends immediately before hcTrampoline.
	ARM64SyncHostCallSavedLROffset = 96
	ARM64SyncHostCallSavedBytes    = 176
	// AMD64 saves its stack pointer and callee-saved GPRs before hcTrampoline.
	AMD64SyncHostCallSavedBytes = 56
	// RV64SyncHostCallSavedBytes is the complete guest park prefix through the
	// bridge SP. Host arguments and results follow this prefix and must not be
	// restored when a parked GC activation is removed.
	RV64SyncHostCallSavedBytes  = 208
	AMD64CallReturnAddressBytes = 8
	// RV64 cold traps restore the production bridge stack and continuation.
	// Offset 16 is occupied by the memory maximum-pages cache.
	RV64TrapContinuationOffset = 32
	RV64TrapReentrySPOffset    = 24
	// RV64NativeContextOffset reserves the legacy spill scratch word for the
	// stable activation context identity. RV64 spills live on its framed stack.
	RV64NativeContextOffset = 48
)

// Basedata offsets are byte distances below the linear-memory base.
const (
	LinMemCurrentPagesOffset = 4
	LinMemLegacyBytesOffset  = 8
	LinMemMaxPagesOffset     = 12
	// MemoryDirPtrOffset points at indexed-memory entries. Ordinary memory-0
	// accesses keep the direct RBX/basedata hot path; memory.grow also consults
	// entry 0 when an optional per-instance quota directory is present.
	// SharedNotifyPendingOffset aliases the unused directory cell in a shared
	// backing only. Shared memories always have separate instance control;
	// the cell publishes whether a wait is registering or already queued,
	// requiring notify to acquire the queue mutex.
	SharedNotifyPendingOffset = 64
	MemoryDirPtrOffset        = 64
	// PrivateZeroPageTokenOffset reuses an unpopulated legacy basedata word.
	// A different host or an older runtime leaves it zero.
	PrivateZeroPageTokenOffset = 56
	PrivateZeroPageToken       = 0x7761676f7a65726f // "wagozero"
	StackFenceOffset           = 72
	MemoryDirEntryBytes        = 24
	MemoryDirBaseOffset        = 0
	// Directory sizes are entry/selected-grow snapshots. Native indexed size
	// and bounds reads use the authoritative fields below MemoryDirBaseOffset's
	// backing pointer so aliases stay coherent across native calls.
	MemoryDirCurrentBytesOffset   = 8  // u64: permits the full 4-GiB memory32 size
	MemoryDirCurrentPagesOffset   = 16 // u32
	MemoryDirPolicyMaxPagesOffset = 20 // u32: zero means no instance quota
	// FuncRefDescPtrOffset is the basedata slot holding the per-instance canonical
	// funcref descriptor array used by table.set/fill/grow/ref.func lowering.
	FuncRefDescPtrOffset = 88
	// TableDirPtrOffset points at an array of table-descriptor pointers indexed by
	// the Wasm table index. Table index 0 continues to use the direct legacy slot
	// at offset 80; native code reads this directory only for nonzero indexes. This
	// reuses the former unused funcref-descriptor count slot; exact descriptor
	// validation is instance-owned and never read that basedata count.
	TableDirPtrOffset = 96
	// TrapCellPtrOffset is the basedata slot holding the address of the trap
	// cell ([linMem - TrapCellPtrOffset], u64), installed once per native entry
	// by the runtime. Only the cold trap path reads it — calls and returns carry
	// no trap protocol. Keep this at 104: signal/trampoline assembly references it.
	TrapCellPtrOffset = 104

	// GlobalsPtrOffset is the basedata slot holding the per-instance globals
	// slot-array pointer, addressed by JIT code as [linMem - GlobalsPtrOffset].
	GlobalsPtrOffset = 112

	// PassiveElemPtrOffset is the basedata slot holding passive element segment
	// descriptors for table.init/elem.drop.
	PassiveElemPtrOffset = 120

	// PassiveDataPtrOffset is the basedata slot holding the per-instance passive
	// data descriptor array used by memory.init/data.drop. Each descriptor is
	// {ptr u64, len u32, pad u32}; data.drop zeroes len.
	PassiveDataPtrOffset = 128

	// ImportDispatchPtrOffset points at per-instance imported-function targets.
	// Entry size/field offsets are runtime.ImportDispatch* constants; entries are
	// ordered by Wasm function-import index.
	ImportDispatchPtrOffset = 136

	// TailArgsOffset is the end of a fixed 128-slot scratch bank used only while
	// a wrapper-ABI tail call tears down the current frame and enters the next
	// one. The bank occupies [linMem-1312, linMem-288), immediately below the
	// fixed basedata fields, and is reused by every tail step without allocation.
	// TODO(runtime-resource-model): replace this temporary implementation limit
	// with an instance-owned spill area that stays stable across context switches.
	TailArgsSlots  = 128
	TailArgsOffset = ActualLinMemByteSize64Offset + TailArgsSlots*8

	// GCNativeViewPtrOffset points at the versioned per-instance collector
	// metadata view used by checked direct struct/array numeric accesses. It is
	// outside the wrapper-tail argument bank so tail staging cannot overwrite it.
	GCNativeViewPtrOffset = 280

	// EHHandlerPtrOffset is retained as the cold-path reset slot for staged
	// exception handling. Native amd64 execution carries the active handler in
	// RBP so concurrent cross-instance throws do not share mutable basedata state.
	EHHandlerPtrOffset = 152

	// EHTagDirPtrOffset points at one exact 64-bit identity per declared/imported
	// exception tag. It occupies the alignment word immediately above the wrapper-
	// tail bank, so all staged arguments and the tag directory remain live at
	// the same time during a cross-instance wrapper transfer.
	EHTagDirPtrOffset = 144

	// FuncRefInternalHomeTag marks a descriptor whose code pointer is an internal
	// register-ABI entry in the same instance. FuncRefCrossInstanceHomeTag marks a
	// retained InstanceExport wrapper descriptor admitted by the bounded root or
	// nested-tail context transfer. FuncRefLocalWrapperHomeTag distinguishes a
	// same-instance wrapper descriptor from a host thunk that shares the caller's
	// basedata. The low 61 bits remain the canonical home linear-memory pointer on
	// supported linux/amd64 hosts.
	FuncRefEntryTagShift                = 61
	FuncRefInternalHomeTag       uint64 = 1 << 63
	FuncRefCrossInstanceHomeTag  uint64 = 1 << 62
	FuncRefLocalWrapperHomeTag   uint64 = 1 << 61
	FuncRefHomeTagMask                  = FuncRefInternalHomeTag | FuncRefCrossInstanceHomeTag | FuncRefLocalWrapperHomeTag
	FuncRefInternalTagValue             = FuncRefInternalHomeTag >> FuncRefEntryTagShift
	FuncRefCrossInstanceTagValue        = FuncRefCrossInstanceHomeTag >> FuncRefEntryTagShift
	FuncRefLocalWrapperTagValue         = FuncRefLocalWrapperHomeTag >> FuncRefEntryTagShift
	FuncRefHostThunkTagValue            = 0

	// Dirty-page tracking slots (u64) read by guardSigHandler on in-bounds
	// write faults when hardware dirty tracking is enabled. Zero bitmap pointer
	// disables dirty tracking with a single branch on the fault path.
	DirtyBitmapPtrOffset    = 240
	DirtyTrackedBytesOffset = 248
	DirtyPageShiftOffset    = 256

	// ActualLinMemByteSize64Offset is the authoritative u64 memory-0 byte-size
	// cache. The legacy u32 cache at offset 8 remains populated for artifact and
	// tooling compatibility, but explicit bounds checks use this field so a full
	// 65,536-page memory32 is representable.
	ActualLinMemByteSize64Offset = 288

	// BasedataSize keeps the linear-memory base 16-byte aligned after the wago
	// extension fields, native GC view, and bounded wrapper-tail argument bank.
	BasedataSize = TailArgsOffset
)

// TagFuncRefHome combines a canonical home pointer with one authoritative entry
// kind. It rejects pointers that collide with the reserved tag bits.
func TagFuncRefHome(home uint64, kind FuncRefEntryKind) (uint64, bool) {
	if home&FuncRefHomeTagMask != 0 {
		return 0, false
	}
	switch kind {
	case FuncRefEntryInternal:
		return home | FuncRefInternalHomeTag, true
	case FuncRefEntryLocalWrapper:
		return home | FuncRefLocalWrapperHomeTag, true
	case FuncRefEntryCrossInstanceWrapper:
		return home | FuncRefCrossInstanceHomeTag, true
	case FuncRefEntryHostThunk:
		return home, true
	default:
		return 0, false
	}
}

// DecodeFuncRefHome returns the exact entry kind and canonical home pointer.
// Multiple simultaneous kind tags are invalid rather than being interpreted by
// bit priority.
func DecodeFuncRefHome(tagged uint64) (FuncRefEntryKind, uint64) {
	home := tagged &^ FuncRefHomeTagMask
	switch tagged & FuncRefHomeTagMask {
	case FuncRefInternalHomeTag:
		return FuncRefEntryInternal, home
	case FuncRefLocalWrapperHomeTag:
		return FuncRefEntryLocalWrapper, home
	case FuncRefCrossInstanceHomeTag:
		return FuncRefEntryCrossInstanceWrapper, home
	case 0:
		return FuncRefEntryHostThunk, home
	default:
		return FuncRefEntryInvalid, home
	}
}
