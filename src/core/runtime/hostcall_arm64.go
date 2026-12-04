// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin || windows) && arm64

package runtime

import (
	"encoding/binary"
	"sync"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// Synchronous host-import re-entry on arm64 uses the same inline capacity and
// checked wide extension policy as amd64, with the arm64 resume stub restoring
// this architecture's saved-register prefix.
const maxHostArity = 64

const arm64TrapHandlerPtrOffset = 32 // reuses runtimePtr basedata slot; 16 overlaps max-pages cache

const (
	hcSavedSP     = 0
	hcSavedX19    = 8
	hcSavedX20    = 16
	hcSavedX21    = 24
	hcSavedX22    = 32
	hcSavedX23    = 40
	hcSavedX24    = 48
	hcSavedX25    = 56
	hcSavedX26    = 64
	hcSavedX27    = 72
	hcSavedLinMem = 80
	hcSavedFP     = 88
	hcSavedLR     = 96
	hcSavedV8     = 104
	hcSavedV9     = 112
	hcSavedV10    = 120
	hcSavedV11    = 128
	hcSavedV12    = 136
	hcSavedV13    = 144
	hcSavedV14    = 152
	hcSavedV15    = 160

	hcTrampoline  = abi.ARM64SyncHostCallSavedBytes
	hcImportIdx   = 184
	hcNArgs       = 188 // u32: low 16 bits = param slots, high 16 bits = result slots
	hcArgs        = 192
	hcResults     = hcArgs + maxHostArity*8
	ctrlFrameSize = hcResults + maxHostArity*8
)

const hostCallPending = 0x10000

const HostCtrlFrameBytes = ctrlFrameSize
const MaxHostArity = maxHostArity

type HostCall func(ctrl uintptr, importIdx uint32, args, results []uint64)

var (
	hostStubOnce sync.Once
	hostStubPtr  uintptr
	hostStubErr  error
	hostStubMem  []byte // process-lifetime owner, including failed rollback
)

func prepareHostResume(ctrl, trap []byte, _ uintptr, stackLimit uintptr) {
	linMem := uintptr(binary.LittleEndian.Uint64(ctrl[hcSavedLinMem:]))
	storeOffHeapU64(linMem-abi.TrapCellPtrOffset, uint64(slicePtr(trap)))
	storeOffHeapU64(linMem-offStackFence, uint64(stackLimit))
	// resumeNative reinstalls the ARM64 trap re-entry SP and continuation PC.
}

func hostCallStubPtr() (uintptr, error) {
	hostStubOnce.Do(func() {
		mem, err := mmapExec(hostCallStub())
		hostStubMem = mem
		if err != nil {
			hostStubErr = err
			return
		}
		hostStubPtr = slicePtr(mem)
	})
	return hostStubPtr, hostStubErr
}

func emitARM64HostParkRegisters(a *a64.Asm, saveFP bool) {
	// Pair adjacent saves without changing the parked-frame layout. These are
	// guest registers, independent of Go's caller-clobbered register rules.
	a.StpOffset(a64.X10, a64.X19, a64.X9, hcSavedSP)
	a.StpOffset(a64.X20, a64.X21, a64.X9, hcSavedX20)
	a.StpOffset(a64.X22, a64.X23, a64.X9, hcSavedX22)
	a.StpOffset(a64.X24, a64.X25, a64.X9, hcSavedX24)
	a.StpOffset(a64.X26, a64.X27, a64.X9, hcSavedX26)
	a.StpOffset(a64.X26, a64.FP, a64.X9, hcSavedLinMem)
	mustEncode(a.Store64(a64.LR, a64.X9, hcSavedLR))
	if saveFP {
		for reg, off := a64.Reg(8), int32(hcSavedV8); reg < 15; reg, off = reg+2, off+16 {
			a.FStpOffset64(reg, reg+1, a64.X9, off)
		}
	}
}

func hostCallStub() []byte {
	var a a64.Asm
	a.AddImm64(a64.X10, a64.SP, 0)
	a.Ldur64(a64.X9, a64.X26, -offCustomCtx)
	emitARM64HostParkRegisters(&a, true)
	a.Ldur64(a64.X10, a64.X26, -abi.TrapCellPtrOffset)
	mustEncode(a.Store64(a64.X9, a64.X10, 8)) // publish the exact active control frame at trap+8
	a.MovImm64(a64.X11, hostCallPending)
	// Publish only from an empty cell. Cancellation may arrive between the
	// guest's last safepoint and this park.
	retry := a.Len()
	a.Ldaxr32(a64.X12, a64.X10)
	alreadyTrapped := a.Cbnz32(a64.X12)
	a.Stlxr32(a64.X12, a64.X11, a64.X10)
	mustEncode(a.PatchBranch19(a.Cbnz32(a64.X12), retry))
	// The trap landing PC is immediately below the re-entry stack pointer.
	landing := a.Len()
	a.LdpOffset(a64.LR, a64.X10, a64.X26, -arm64TrapHandlerPtrOffset)
	a.AddImm64(a64.SP, a64.X10, 0)
	a.Ret()
	mustEncode(a.PatchBranch19(alreadyTrapped, a.Len()))
	a.Clrex()
	mustEncode(a.PatchBranch26(a.Branch(), landing))
	return a.B
}

func mustEncode(ok bool) {
	if !ok {
		panic("arm64 host-call stub encoding failed")
	}
}

const registerFixedHostCtrlFrames = false

func (e *Engine) validateUnregisteredHostCtrl(uintptr) error { return nil }
