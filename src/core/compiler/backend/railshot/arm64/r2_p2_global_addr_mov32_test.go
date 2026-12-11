// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestR2P2DirectGlobalAddrAndSingleMov32(t *testing.T) {
	// Module with:
	// - linear memory (1 page)
	// - 1 mutable i32 global (global 0, pinned in a register in a loop)
	// - func 0: (param p0 i32, p1 i32) -> i32
	//     loops n times doing:
	//       p0 = p1 (local.set 0 (local.get 1))
	//       acc += i32.load offset=4 (global.get 0) + i32.load offset=4 (local.get 0)
	typeSec := []byte{1, 0x60, 2, 0x7f, 0x7f, 1, 0x7f}
	funcSec := []byte{1, 0}
	memSec := []byte{1, 0x00, 1}
	// Global 0: mutable i32 = 0
	globalSec := []byte{1, 0x7f, 0x01, 0x41, 0x00, 0x0b}

	// locals: param 0 (p0), param 1 (p1), local 2 (acc), local 3 (i)
	var body []byte
	body = append(body, 0x03, 0x40) // loop
	// p0 = p1 (triggers canonical i32 local assignment!)
	body = append(body, 0x20, 0x01, 0x21, 0x00)
	// acc += i32.load offset=4 (global.get 0)
	body = append(body, 0x20, 0x02, 0x23, 0x00, 0x28, 0x02, 0x04, 0x6a, 0x21, 0x02)
	// acc += i32.load offset=4 (local.get 0) + i32.load offset=8 (local.get 0)
	body = append(body, 0x20, 0x02, 0x20, 0x00, 0x28, 0x02, 0x04, 0x6a, 0x20, 0x00, 0x28, 0x02, 0x08, 0x6a, 0x21, 0x02)
	// i = i + 1; br_if 0 (i < p1)
	body = append(body, 0x20, 0x03, 0x41, 0x01, 0x6a, 0x22, 0x03, 0x20, 0x01, 0x48, 0x0d, 0x00)
	body = append(body, 0x0b, 0x20, 0x02, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 1)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{2, 0x7f}}, body)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(5, memSec)...)
	mod = append(mod, wasmSection(6, globalSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)

	m, err := wasm.DecodeModule(mod)
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true})
	if err != nil {
		t.Fatalf("CompileModuleWith failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}

	start := cm.Entry[0]
	end := len(cm.Code)
	loopStart, loopEnd, ok := findTightestBackBranchLoop(cm.Code, start, end)
	if !ok {
		t.Fatalf("failed to locate loop")
	}
	// Assert NO redundant self-zext `MOV Wd, Wd` (`ORR Wd, WZR, Wd`: 0x2a0003e0 | d<<16 | d)
	// immediately following a 64-bit MOV Xd, Xs inside the loop!
	for off := loopStart; off+4 <= loopEnd; off += 4 {
		w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
		if w&0xffe0ffe0 == 0x2a0003e0 {
			rd := w & 31
			rm := (w >> 16) & 31
			if rd == rm && off > loopStart {
				prev := binary.LittleEndian.Uint32(cm.Code[off-4 : off])
				if prev&0xffe0ffe0 == 0xaa0003e0 && (prev&31) == rd {
					t.Fatalf("redundant MOV X%d, X%d followed by MOV W%d, W%d at offset %d",
						rd, (prev>>16)&31, rd, rd, off)
				}
			}
		}
	}
}
