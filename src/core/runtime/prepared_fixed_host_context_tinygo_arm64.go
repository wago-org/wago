// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (linux || darwin) && arm64 && tinygo

package runtime

import (
	"encoding/binary"
	"fmt"
	"unsafe"
)

// Reuse one prepared continuation for the whole call. Callbacks still run on
// the Go stack between native segments, with their ordinary panic and GC paths.
func (e *Engine) tryInlinePreparedHostContext(p *PreparedHostScalarCall, context unsafe.Pointer, fixed FixedScalarHostContextCall, integer bool) (bool, error) {
	if !tinygoPreparedIntForImage || !integer {
		return false, nil
	}
	// The integer certificate excludes guest FP/SIMD register use, so the
	// continuation can leave the host's FP registers in place.
	entry := tinygoARM64ResumePtr(true)
	entries := tinygoARM64Entries.Load()
	if entry == 0 || entries == nil {
		return false, nil
	}
	continuation := tinygoARM64FuncValue{fnptr: entry}
	resume := *(*func(uintptr, uintptr, uintptr, uintptr, uint64, uintptr) uint64)(unsafe.Pointer(&continuation))
	initial := tinygoARM64FuncValue{context: p.code, fnptr: entries.integerWrapper}
	enter := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uint64)(unsafe.Pointer(&initial))
	trampoline := p.ctrl[hcTrampoline:]
	previous := binary.LittleEndian.Uint64(trampoline)
	binary.LittleEndian.PutUint64(trampoline, uint64(entries.integerPark))
	defer binary.LittleEndian.PutUint64(trampoline, previous)
	root := slicePtr(p.ctrl)
	trap := slicePtr(p.trap)
	// The prepared call holds the engine's stack reservation for every segment.
	stackTop, stackLimit := e.nativeResumeStackTop(), e.StackLimit()
	// A normal guest return lands in the original entry thunk's epilogue.
	// Use the integer frame layout on entry and every re-entry.
	outcome := enter(slicePtr(p.serArgs), p.linMemBase, trap, slicePtr(p.results), e.stackTop, root)
	for {
		switch code := uint32(outcome); code {
		case tinygoARM64PreparedHostPending:
			result := fixed(context, outcome>>32, 0)
			outcome = resume(root, stackTop, trap, stackLimit, result, entries.integerPark)
		case 0:
			return true, nil
		case hostCallPending, tinygoARM64HostBadAdmission:
			// An ordinary park can only come from a different control frame.
			return true, fmt.Errorf("jit: bounded host segment escaped its admitted import")
		default:
			return true, trapErrorFromBuffer(TrapCode(code), p.trap)
		}
	}
}
