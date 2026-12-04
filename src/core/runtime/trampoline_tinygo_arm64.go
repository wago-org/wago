// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin || windows) && arm64 && tinygo

package runtime

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/internal/buildfeatures"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

const tinygoPreparedIntForImage = buildfeatures.StandaloneDirectIntFixed
const tinygoPreparedLightIntForImage = tinygoPreparedIntForImage && buildfeatures.StandaloneDirectIntBoundedLight

// TinyGo cannot assemble the Plan9 arm64 trampolines. Its indirect func calls
// use AAPCS64: X0-X3 carry the wrapper arguments, X4 carries the foreign stack
// address, and X5 carries the function value's native-code pointer.

type tinygoARM64FuncValue struct {
	context uintptr
	fnptr   uintptr
}

type tinygoARM64EntryPoints struct {
	wrapper        uintptr
	integerWrapper uintptr
	integerPark    uintptr
	lightInt       uintptr
	fullInt        uintptr
}

var (
	tinygoARM64Entries atomic.Pointer[tinygoARM64EntryPoints]
	tinygoARM64EntryMu sync.Mutex
	tinygoMmapExec     = mmapExec
)

func tinygoARM64Store(a *a64.Asm, src, base a64.Reg, off uint32) {
	if !a.Store64(src, base, off) {
		panic("wago: arm64 TinyGo trampoline store is not encodable")
	}
}

func tinygoARM64Load(a *a64.Asm, dst, base a64.Reg, off uint32) {
	if !a.Load64(dst, base, off) {
		panic("wago: arm64 TinyGo trampoline load is not encodable")
	}
}

func tinygoARM64SaveGoContext(a *a64.Asm, top a64.Reg, saveFP bool) {
	frame := uint32(tinygoARM64PreparedFrameBytes)
	if saveFP {
		frame = 176
	}
	a.SubImm64(top, top, frame)
	a.AddImm64(a64.X11, a64.SP, 0)
	tinygoARM64Store(a, a64.X11, top, 0)
	for reg, off := a64.X19, int32(8); reg < a64.LR; reg, off = reg+2, off+16 {
		a.StpOffset(reg, reg+1, top, off)
	}
	if saveFP {
		for reg, off := a64.Reg(8), int32(104); reg < 15; reg, off = reg+2, off+16 {
			a.FStpOffset64(reg, reg+1, top, off)
		}
	}
}

const (
	tinygoARM64PreparedTrapOffset  = 112
	tinygoARM64PreparedFrameBytes  = tinygoARM64PreparedTrapOffset + 16
	tinygoARM64HostBadAdmission    = hostCallPending + 1
	tinygoARM64PreparedHostPending = hostCallPending + 2
)

// An admitted integer host call returns directly to the owner with its
// argument and a pending marker in X0. Only traps use the shared trap cell.
func tinygoARM64PreparedHostPark() []byte {
	var a a64.Asm
	a.Ldur64(a64.X9, a64.X26, -offCustomCtx)
	a.Ldur64(a64.X12, a64.X26, -offTrapStackReentry)
	a.LdpOffset(a64.X10, a64.X11, a64.X12, tinygoARM64PreparedTrapOffset)
	a.Ldar(a64.X0, a64.X10, 4)
	trapped := a.Cbnz32(a64.X0)
	a.CmpReg64(a64.X9, a64.X11)
	wrongFrame := a.Bcond(a64.CondNE)
	tinygoARM64Load(&a, a64.X11, a64.X9, hcImportIdx)
	a.MovImm64(a64.X13, uint64(0x10001)<<32)
	a.CmpReg64(a64.X11, a64.X13)
	wrongShape := a.Bcond(a64.CondNE)
	a.AddImm64(a64.X10, a64.SP, 0)
	emitARM64HostParkRegisters(&a, false)
	mustEncode(a.Load32(a64.X11, a64.X9, hcArgs))
	a.MovImm64(a64.X0, tinygoARM64PreparedHostPending)
	a.OrrShiftedReg(a64.X0, a64.X0, a64.X11, a64.RegShiftLSL, 32, false)
	restore := a.Len()
	a.AddImm64(a64.SP, a64.X12, 0)
	tinygoARM64RestoreGoContext(&a, false)
	reject := a.Len()
	a.MovImm64(a64.X0, tinygoARM64HostBadAdmission)
	mustEncode(a.PatchBranch26(a.Branch(), restore))
	mustEncode(a.PatchBranch19(trapped, restore))
	mustEncode(a.PatchBranch19(wrongFrame, reject))
	mustEncode(a.PatchBranch19(wrongShape, reject))
	return a.B
}

func tinygoARM64ReturnPreparedTrap(a *a64.Asm) {
	tinygoARM64Load(a, a64.X9, a64.SP, tinygoARM64PreparedTrapOffset)
	a.Ldar(a64.X0, a64.X9, 4)
	tinygoARM64RestoreGoContext(a, false)
}

func tinygoARM64RestoreGoContext(a *a64.Asm, saveFP bool) {
	for reg, off := a64.X19, int32(8); reg < a64.LR; reg, off = reg+2, off+16 {
		a.LdpOffset(reg, reg+1, a64.SP, off)
	}
	if saveFP {
		for reg, off := a64.Reg(8), int32(104); reg < 15; reg, off = reg+2, off+16 {
			a.FLdpOffset64(reg, reg+1, a64.SP, off)
		}
	}
	tinygoARM64Load(a, a64.X11, a64.SP, 0)
	a.AddImm64(a64.SP, a64.X11, 0)
	a.Ret()
}

func tinygoARM64EntryCode(saveFP bool) []byte {
	var a a64.Asm
	a.MovReg64(a64.X10, a64.X4)
	tinygoARM64SaveGoContext(&a, a64.X10, saveFP)
	a.AddImm64(a64.SP, a64.X10, 0)
	a.MovReg64(a64.X22, a64.ZR) // No active Wasm exception handler at entry.
	a.MovImm64(a64.FP, 0)
	a.Stur64(a64.X10, a64.X1, -offTrapStackReentry)
	continuation := a.Adr(a64.X11)
	a.Stur64(a64.X11, a64.X1, -arm64TrapHandlerPtrOffset)
	if saveFP {
		a.Blr(a64.X5)
	} else {
		// The prepared entry takes an extra control-frame argument in X5.
		a.StpOffset(a64.X2, a64.X5, a64.SP, tinygoARM64PreparedTrapOffset)
		a.Blr(a64.X6)
	}
	epilogue := a.Len()
	if !a.PatchAdr(continuation, epilogue) {
		panic("wago: arm64 TinyGo trampoline continuation is out of range")
	}
	if saveFP {
		tinygoARM64RestoreGoContext(&a, true)
	} else {
		tinygoARM64ReturnPreparedTrap(&a)
	}
	return a.B
}

// The thunk code has no Engine-specific addresses. Every Engine keeps the
// physical top of its own foreign stack and passes it on entry.
func (*Engine) initNativeEntry() error {
	if tinygoARM64Entries.Load() != nil {
		return nil
	}
	return initTinyGoARM64Entries()
}

//go:noinline
func initTinyGoARM64Entries() error {
	tinygoARM64EntryMu.Lock()
	defer tinygoARM64EntryMu.Unlock()
	if tinygoARM64Entries.Load() != nil {
		return nil
	}
	wrapper := tinygoARM64EntryCode(true)
	var integerWrapper, lightInt, fullInt, integerPark []byte
	if tinygoPreparedIntForImage {
		integerWrapper = tinygoARM64EntryCode(false)
		fullInt = tinygoARM64IntEntryCode(false)
		integerPark = tinygoARM64PreparedHostPark()
	}
	if tinygoPreparedLightIntForImage {
		lightInt = tinygoARM64IntEntryCode(true)
	}
	code := make([]byte, 0, len(wrapper)+len(integerWrapper)+len(lightInt)+len(fullInt)+len(integerPark))
	code = append(code, wrapper...)
	code = append(code, integerWrapper...)
	code = append(code, lightInt...)
	code = append(code, fullInt...)
	code = append(code, integerPark...)
	mem, err := tinygoMmapExec(code)
	if err != nil {
		return fmt.Errorf("tinygo entry trampoline: %w", err)
	}
	// This one executable image stays mapped for the process lifetime.
	base := uintptr(unsafe.Pointer(&mem[0]))
	entries := &tinygoARM64EntryPoints{wrapper: base}
	if tinygoPreparedIntForImage {
		entries.integerWrapper = base + uintptr(len(wrapper))
		lightEntry := entries.integerWrapper + uintptr(len(integerWrapper))
		entries.fullInt = lightEntry + uintptr(len(lightInt))
		entries.integerPark = entries.fullInt + uintptr(len(fullInt))
		if tinygoPreparedLightIntForImage {
			entries.lightInt = lightEntry
		}
	}
	tinygoARM64Entries.Store(entries)
	return nil
}

func enterNative(code, serArgs, linMem, trap, results, stackTop uintptr) {
	entries := tinygoARM64Entries.Load()
	if entries == nil || stackTop == 0 {
		markTinyGoTrampolineFailure(trap)
		return
	}
	enterTinyGoARM64Native(entries.wrapper, code, serArgs, linMem, trap, results, stackTop)
}

func enterTinyGoARM64Native(wrapper, code, serArgs, linMem, trap, results, stackTop uintptr) {
	fv := tinygoARM64FuncValue{context: code, fnptr: wrapper}
	call := *(*func(a, b, c, d, e uintptr))(unsafe.Pointer(&fv))
	call(serArgs, linMem, trap, results, stackTop)
}

var tinygoARM64ResumeMu sync.Mutex
var tinygoARM64ResumeEntry, tinygoARM64IntegerResumeEntry atomic.Uintptr

func tinygoARM64ResumeCode(preparedInteger bool) []byte {
	var a a64.Asm
	const ctrl, top = a64.X0, a64.X1
	trapped := -1
	if preparedInteger {
		// X2-X5 carry the trap cell, fence, result and prepared park entry.
		// The park marker came back in X0. A trap in the shared cell wins
		// without a read-modify-write, including cancellation in the callback.
		mustEncode(a.Store64(a64.ZR, a64.X2, 16))
		a.Ldar(a64.X10, a64.X2, 4)
		trapped = a.Cbnz32(a64.X10)
	}
	tinygoARM64SaveGoContext(&a, top, !preparedInteger)
	tinygoARM64Load(&a, a64.X26, ctrl, hcSavedLinMem)
	if preparedInteger {
		a.StpOffset(a64.X2, ctrl, top, tinygoARM64PreparedTrapOffset)
		tinygoARM64Store(&a, a64.X4, ctrl, hcResults)
		// Re-entry while parked may have rebound the shared control data.
		tinygoARM64Store(&a, a64.X5, ctrl, hcTrampoline)
		a.Stur64(a64.X2, a64.X26, -abi.TrapCellPtrOffset)
		a.Stur64(a64.X3, a64.X26, -offStackFence)
	}
	a.Stur64(top, a64.X26, -offTrapStackReentry)
	continuation := a.Adr(a64.X11)
	a.Stur64(a64.X11, a64.X26, -arm64TrapHandlerPtrOffset)

	a.LdpOffset(a64.X11, a64.X19, ctrl, hcSavedSP)
	for reg, off := a64.X20, int32(hcSavedX20); reg < a64.X27; reg, off = reg+2, off+16 {
		a.LdpOffset(reg, reg+1, ctrl, off)
	}
	a.LdpOffset(a64.FP, a64.LR, ctrl, hcSavedFP)
	if !preparedInteger {
		for reg, off := a64.Reg(8), int32(hcSavedV8); reg < a64.Reg(15); reg, off = reg+2, off+16 {
			a.FLdpOffset64(reg, reg+1, ctrl, off)
		}
	}
	a.AddImm64(a64.SP, a64.X11, 0)
	a.Br(a64.LR)

	epilogue := a.Len()
	if !a.PatchAdr(continuation, epilogue) {
		panic("wago: arm64 TinyGo resume continuation is out of range")
	}
	if preparedInteger {
		tinygoARM64ReturnPreparedTrap(&a)
	} else {
		tinygoARM64RestoreGoContext(&a, true)
	}
	if trapped >= 0 {
		mustEncode(a.PatchBranch19(trapped, a.Len()))
		a.MovReg64(a64.X0, a64.X10)
		a.Ret()
	}
	return a.B
}

func tinygoARM64ResumePtr(preparedInteger bool) uintptr {
	slot := &tinygoARM64ResumeEntry
	if preparedInteger {
		slot = &tinygoARM64IntegerResumeEntry
	}
	if entry := slot.Load(); entry != 0 {
		return entry
	}
	tinygoARM64ResumeMu.Lock()
	defer tinygoARM64ResumeMu.Unlock()
	if entry := slot.Load(); entry != 0 {
		return entry
	}
	mem, err := tinygoMmapExec(tinygoARM64ResumeCode(preparedInteger))
	if err != nil {
		return 0
	}
	entry := uintptr(unsafe.Pointer(&mem[0]))
	slot.Store(entry)
	return entry
}

func resumeNative(ctrl, foreignStackTop uintptr) {
	entry := tinygoARM64ResumePtr(false)
	if entry == 0 {
		markTinyGoResumeFailure(ctrl)
		return
	}
	fv := tinygoARM64FuncValue{fnptr: entry}
	call := *(*func(a, b uintptr))(unsafe.Pointer(&fv))
	call(ctrl, foreignStackTop)
}
