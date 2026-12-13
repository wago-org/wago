// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"math/bits"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// A root scalar if immediately followed by the function end has no later local
// reads on either path. Bound the scan and decline inline, EH and custom bodies.
func (f *fn) terminalScalarIf(r *wasm.Reader, kind ctrlKind, params, results int) bool {
	wantDepth := 1
	if kind == cfBlock {
		wantDepth = 0
	}
	if !f.opt(optMergeNextUse) || f.nLocals > 64 || !f.usesCalls || f.moduleEH || len(f.customInstructions) != 0 || f.inlineDepth != 0 || len(f.ctrl) < 1 || params != 0 || results != 1 || len(f.ft.Results) != 1 || f.depth() != wantDepth || r.BytesLeft() > 4096 {
		return false
	}
	if f.gcFrameRoots != nil && !f.gcDisableLegacyHandleCast {
		return false
	}
	allowRef := f.gcDisableLegacyHandleCast
	isGP := func(typ wasm.ValType) bool {
		return typ == wasm.I32 || typ == wasm.I64 || (allowRef && typ.Kind() == wasm.ValRef)
	}
	for _, typ := range f.ft.Params {
		if !isGP(typ) {
			return false
		}
	}
	if !isGP(f.ft.Results[0]) {
		return false
	}
	index := int(f.traceFuncIdx) - f.importedFunctionCount()
	if index < 0 || index >= len(f.m.Code) {
		return false
	}
	for _, run := range f.m.Code[index].Locals.Runs {
		if !isGP(run.Type) {
			return false
		}
	}
	for _, typ := range f.localType {
		if typ != mtI32 && typ != mtI64 {
			return false
		}
	}
	if typ := mtOf(f.ft.Results[0]); typ != mtI32 && typ != mtI64 {
		return false
	}
	copy := *r
	depth := 0
	for copy.HasNext() {
		op, err := copy.Byte()
		if err != nil || f.classifier.SkipImmediate(&copy, op) != nil {
			return false
		}
		switch op {
		case 0x02, 0x03, 0x04, 0x1f:
			depth++
		case 0x0b:
			if depth == 0 {
				if nb, ok := copy.Peek(); ok {
					if nb == 0x0f {
						return true
					}
					if nb == 0x0c { // `br <lbl>` targeting an already-terminal enclosing frame
						_, _ = copy.Byte()
						if lbl, err := copy.U32(); err == nil {
							fi := len(f.ctrl) - 1 - int(lbl)
							if fi >= 0 && fi < len(f.ctrl) && (f.ctrl[fi].kind == cfFunc || f.frameLocalsDie(&f.ctrl[fi])) {
								return true
							}
						}
						return false
					}
				}
				for i := 1; i < len(f.ctrl); i++ {
					outer := &f.ctrl[i]
					if outer.resultN != results || outer.height != 0 || (outer.kind != cfBlock && outer.kind != cfLoop && outer.kind != cfIf) {
						return false
					}
				}
				if copy.BytesLeft() != len(f.ctrl) {
					return false
				}
				for i := 0; i < len(f.ctrl); i++ {
					next, err := copy.Byte()
					if err != nil || next != 0x0b {
						return false
					}
				}
				return !copy.HasNext()
			}
			depth--
		}
	}
	return false
}

// The all-dirty snapshot is zero, which ordinary merge snapshots use as their
// absent sentinel. A terminal if has an explicit entry snapshot even then.
func (f *fn) restoreTerminalIfEntry(fr *ctrlFrame) {
	state := f.frameEntryState(fr)
	for m := f.pinSlotMask; m != 0; m &= m - 1 {
		slot := bits.TrailingZeros64(m)
		x := int(f.pinnedLocals[slot])
		f.locals[x].state = state.get(slot)
	}
}

// Once the operand stack and arguments have been captured for a call, locals
// without any remaining read in this terminal arm need no canonical store.
// Reject all remaining control flow except closing ends: no path can return to
// an earlier read, and the terminal-if proof excludes later function reads.
func (f *fn) discardDeadTerminalCallLocals() {
	if !f.opt(optMergeNextUse) || f.inlineDepth != 0 || len(f.ctrl) == 0 || !f.frameLocalsDie(&f.ctrl[len(f.ctrl)-1]) {
		return
	}
	index := int(f.traceFuncIdx) - f.importedFunctionCount()
	if index < 0 || index >= len(f.m.Code) {
		return
	}
	r := wasm.ReaderFrom(f.m.Code[index].BodyBytes)
	if f.wasmPC < f.tracePCBase || r.JumpTo(int(f.wasmPC-f.tracePCBase)) != nil || r.BytesLeft() > 4096 {
		return
	}
	op, err := r.Byte()
	if err != nil || op != 0x10 {
		return
	}
	if _, err = r.U32(); err != nil {
		return
	}
	var reads uint64
	depth := 0
	for r.HasNext() {
		op, err = r.Byte()
		if err != nil {
			return
		}
		if op == 0x20 {
			local, e := r.U32()
			if e != nil || local >= 64 {
				return
			}
			reads |= uint64(1) << local
			continue
		}
		if depth == 0 && (op == 0x05 || op == 0x0b || op == 0x0f) {
			break
		}
		// The admitted terminal arm needs only numeric/GC/ref operators, local
		// writes, calls, drops and closing ends. Unknown extensions decline.
		if !(op == 0x0b || op == 0x10 || op == 0x1a || op == 0x21 || op == 0x22 ||
			(op >= 0x41 && op <= 0xc4) ||
			(f.gcDisableLegacyHandleCast && (op == 0xfb || (op >= 0xd0 && op <= 0xd4)))) {
			return
		}
		if f.classifier.SkipImmediate(&r, op) != nil {
			return
		}
	}
	var refMask uint64
	if f.gcFrameRoots != nil {
		for _, loc := range f.gcFrameRoots.Locals {
			if loc.Index < 64 {
				refMask |= 1 << loc.Index
			}
		}
	}
	for x := 0; x < f.nLocals; x++ {
		if reads&(uint64(1)<<x) == 0 && f.locals[x].state == lsReg {
			if x < 64 && refMask&(1<<uint(x)) != 0 && f.gcCallDeadRefMask&(1<<uint(x)) == 0 {
				continue // preserve live GC frame root for exact StackMap
			}
			f.locals[x].state = lsMem
			f.stats.peep("terminal-call-local-store-elide")
		}
	}
}
