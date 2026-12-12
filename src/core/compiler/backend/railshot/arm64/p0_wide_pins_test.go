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

func encodeU32(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			dst = append(dst, b|0x80)
		} else {
			return append(dst, b)
		}
	}
}

func encodeF32(dst []byte, bits uint32) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], bits)
	return append(dst, buf[:]...)
}

func encodeF64(dst []byte, bits uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], bits)
	return append(dst, buf[:]...)
}

func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = encodeU32(out, uint32(len(payload)))
	return append(out, payload...)
}

func wasmFuncBody(locals [][2]uint32, code []byte) []byte {
	var body []byte
	body = encodeU32(body, uint32(len(locals)))
	for _, l := range locals {
		body = encodeU32(body, l[0])
		body = append(body, byte(l[1]))
	}
	body = append(body, code...)
	var out []byte
	out = encodeU32(out, uint32(len(body)))
	return append(out, body...)
}

// isSPStackLoadOrStore reports whether an AArch64 instruction is an unsigned-offset
// or LDP/STP load/store (GP or FP/SIMD) with base register Rn == SP (31).
func isSPStackLoadOrStore(word uint32) bool {
	rn := (word >> 5) & 31
	if rn != 31 {
		return false
	}
	// Unsigned immediate load/store: bits [29:27] == 111, bits [25:24] == 01
	if (word>>27)&7 == 7 && (word>>24)&3 == 1 {
		return true
	}
	// LDP/STP (signed offset/pre/post): bits [29:27] == 101
	if (word>>27)&7 == 5 {
		return true
	}
	return false
}

// findTightestBackBranchLoop returns the [start, end] byte range (inclusive) of
// the smallest backward branch (B, B.cond, CBZ/CBNZ) inside code[start:end].
func findTightestBackBranchLoop(code []byte, start, end int) (int, int, bool) {
	bestLen := int(^uint(0) >> 1)
	bestStart, bestEnd := 0, 0
	found := false
	for off := start; off+4 <= end; off += 4 {
		w := binary.LittleEndian.Uint32(code[off : off+4])
		var rel int32
		hasBranch := false
		switch {
		case (w >> 26) == 0x05: // B imm26
			imm := int32(w & 0x03ffffff)
			if imm&(1<<25) != 0 {
				imm |= ^int32(0x03ffffff)
			}
			rel = imm * 4
			hasBranch = true
		case (w>>24) == 0x54 && (w&(1<<4)) == 0: // B.cond imm19
			imm := int32((w >> 5) & 0x7ffff)
			if imm&(1<<18) != 0 {
				imm |= ^int32(0x7ffff)
			}
			rel = imm * 4
			hasBranch = true
		case (w>>25)&0x3f == 0x1a: // CBZ/CBNZ imm19
			imm := int32((w >> 5) & 0x7ffff)
			if imm&(1<<18) != 0 {
				imm |= ^int32(0x7ffff)
			}
			rel = imm * 4
			hasBranch = true
		}
		if hasBranch && rel < 0 {
			target := off + int(rel)
			if target >= start && target < off {
				loopLen := off - target
				if loopLen < bestLen {
					bestLen = loopLen
					bestStart = target
					bestEnd = off
					found = true
				}
			}
		}
	}
	return bestStart, bestEnd, found
}

func buildP0WideLocalsWasm() []byte {
	// Type section:
	// 0: (i32) -> (i32)
	// 1: (i32) -> (f32)
	// 2: (i32) -> (f64)
	typeSec := []byte{
		3,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7d,
		0x60, 1, 0x7f, 1, 0x7c,
	}
	funcSec := []byte{3, 0, 1, 2}

	coldCode := []byte{
		0x20, 0x00, // local.get 0
		0x41, 0x01, // i32.const 1
		0x6a, // i32.add
		0x0b, // end
	}

	// func 1: 80 locals (1 i32 param + 29 i32 + 50 f32), hot FP loop + cold call
	var code80 []byte
	code80 = append(code80,
		0x20, 0x00, 0x41, 0x00, 0x48, // n < 0
		0x04, 0x40,
		0x20, 0x00, 0x10, 0x00, 0x1a, // drop call 0(n)
		0x0b,
	)
	code80 = append(code80, 0x43)
	code80 = encodeF32(code80, 0x3fc00000) // 1.5
	code80 = append(code80, 0x21)
	code80 = encodeU32(code80, 72)

	code80 = append(code80, 0x43)
	code80 = encodeF32(code80, 0x3f000000) // 0.5
	code80 = append(code80, 0x21)
	code80 = encodeU32(code80, 70)

	code80 = append(code80, 0x43)
	code80 = encodeF32(code80, 0x40000000) // 2.0
	code80 = append(code80, 0x21)
	code80 = encodeU32(code80, 71)

	code80 = append(code80, 0x03, 0x40) // loop
	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 70)
	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 72)
	code80 = append(code80, 0x92, 0x21)
	code80 = encodeU32(code80, 70)

	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 71)
	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 70)
	code80 = append(code80, 0x92, 0x21)
	code80 = encodeU32(code80, 71)

	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 25)
	code80 = append(code80, 0x41, 0x01, 0x6a, 0x22)
	code80 = encodeU32(code80, 25)
	code80 = append(code80, 0x20, 0x00, 0x48, 0x0d, 0x00)
	code80 = append(code80, 0x0b) // end loop
	code80 = append(code80, 0x20)
	code80 = encodeU32(code80, 71)
	code80 = append(code80, 0x0b)

	// func 2: 300 locals (1 i32 param + 149 i32 + 150 f64), hot loop using locals 140, 260, 270
	var code300 []byte
	code300 = append(code300,
		0x20, 0x00, 0x41, 0x00, 0x48,
		0x04, 0x40,
		0x20, 0x00, 0x10, 0x00, 0x1a,
		0x0b,
	)
	code300 = append(code300, 0x44)
	code300 = encodeF64(code300, 0x3ff4000000000000) // 1.25
	code300 = append(code300, 0x21)
	code300 = encodeU32(code300, 270)

	code300 = append(code300, 0x03, 0x40) // loop
	code300 = append(code300, 0x20)
	code300 = encodeU32(code300, 260)
	code300 = append(code300, 0x20)
	code300 = encodeU32(code300, 270)
	code300 = append(code300, 0xa0, 0x21)
	code300 = encodeU32(code300, 260)

	code300 = append(code300, 0x20)
	code300 = encodeU32(code300, 140)
	code300 = append(code300, 0x41, 0x01, 0x6a, 0x22)
	code300 = encodeU32(code300, 140)
	code300 = append(code300, 0x20, 0x00, 0x48, 0x0d, 0x00)
	code300 = append(code300, 0x0b)
	code300 = append(code300, 0x20)
	code300 = encodeU32(code300, 260)
	code300 = append(code300, 0x0b)

	var codeSec []byte
	codeSec = encodeU32(codeSec, 3)
	codeSec = append(codeSec, wasmFuncBody(nil, coldCode)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{29, 0x7f}, {50, 0x7d}}, code80)...)
	codeSec = append(codeSec, wasmFuncBody([][2]uint32{{149, 0x7f}, {150, 0x7c}}, code300)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, wasmSection(1, typeSec)...)
	mod = append(mod, wasmSection(3, funcSec)...)
	mod = append(mod, wasmSection(10, codeSec)...)
	return mod
}

func TestP0WideLocalsPinnedGPAndFP(t *testing.T) {
	m, err := wasm.DecodeModule(buildP0WideLocalsWasm())
	if err != nil {
		t.Fatalf("wasm.DecodeModule failed: %v", err)
	}
	cm, err := CompileModule(m)
	if err != nil {
		t.Fatalf("CompileModule failed: %v", err)
	}
	if cm.CodeImage != nil {
		defer cm.CodeImage.Close()
	}

	// Verify 0 SP-based loads/stores inside the hot loop of both func 1 (80 locals)
	// and func 2 (300 locals).
	for _, tc := range []struct {
		name string
		fIdx int
	}{
		{"loop80", 1},
		{"loop300", 2},
	} {
		start := cm.Entry[tc.fIdx]
		end := len(cm.Code)
		if tc.fIdx+1 < len(cm.Entry) {
			end = cm.Entry[tc.fIdx+1]
		}
		loopStart, loopEnd, ok := findTightestBackBranchLoop(cm.Code, start, end)
		if !ok {
			t.Fatalf("%s: failed to locate back-branch loop in [%d, %d)", tc.name, start, end)
		}
		spMemOps := 0
		for off := loopStart; off <= loopEnd; off += 4 {
			w := binary.LittleEndian.Uint32(cm.Code[off : off+4])
			if isSPStackLoadOrStore(w) {
				spMemOps++
			}
		}
		if spMemOps != 0 {
			t.Fatalf("%s: expected 0 SP loads/stores in hot loop [%d..%d] (%d bytes), got %d",
				tc.name, loopStart, loopEnd, loopEnd-loopStart+4, spMemOps)
		}
	}
}
