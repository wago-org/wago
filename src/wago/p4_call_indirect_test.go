// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/wago-org/wago"
)

func p4EncodeU32(dst []byte, v uint32) []byte {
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

func p4EncodeF32(dst []byte, f float32) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], math.Float32bits(f))
	return append(dst, buf[:]...)
}

func p4Section(id byte, payload []byte) []byte {
	out := []byte{id}
	out = p4EncodeU32(out, uint32(len(payload)))
	return append(out, payload...)
}

func p4FuncBody(locals [][2]uint32, code []byte) []byte {
	var body []byte
	body = p4EncodeU32(body, uint32(len(locals)))
	for _, l := range locals {
		body = p4EncodeU32(body, l[0])
		body = append(body, byte(l[1]))
	}
	body = append(body, code...)
	var out []byte
	out = p4EncodeU32(out, uint32(len(body)))
	return append(out, body...)
}

// buildP4VirtualDispatchWasm builds a module with:
//   - 4 small f32 -> f32 functions in a funcref table (indices 0..3)
//   - 1 wrong-signature i32 -> i32 function at table index 4
//   - table size 6 (index 5 is null)
//   - exported `dispatch(n: i32, x: f32) -> f32` looping n times calling table[i & 3](x)
//   - exported `call_slot(slot: i32, x: f32) -> f32` for trap testing
func buildP4VirtualDispatchWasm() []byte {
	// Type 0: (f32) -> (f32)
	// Type 1: (i32) -> (i32)
	// Type 2: (i32, f32) -> (f32)
	typeSec := []byte{
		3,
		0x60, 1, 0x7d, 1, 0x7d,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 2, 0x7f, 0x7d, 1, 0x7d,
	}
	// funcs 0..3: type 0; func 4: type 1; func 5 (dispatch): type 2; func 6 (call_slot): type 2
	funcSec := []byte{7, 0, 0, 0, 0, 1, 2, 2}
	// Table 0: funcref, min=6
	tableSec := []byte{1, 0x70, 0x00, 6}
	// Export dispatch (func 5), call_slot (func 6)
	exportSec := []byte{2}
	exportSec = append(exportSec, 8)
	exportSec = append(exportSec, []byte("dispatch")...)
	exportSec = append(exportSec, 0x00, 5)
	exportSec = append(exportSec, 9)
	exportSec = append(exportSec, []byte("call_slot")...)
	exportSec = append(exportSec, 0x00, 6)
	// Elem: active table 0 offset 0 -> funcs 0, 1, 2, 3, 4
	elemSec := []byte{1, 0x00, 0x41, 0x00, 0x0b, 5, 0, 1, 2, 3, 4}

	// func 0: x + 1.0
	var c0 []byte
	c0 = append(c0, 0x20, 0x00, 0x43)
	c0 = p4EncodeF32(c0, 1.0)
	c0 = append(c0, 0x92, 0x0b)
	// func 1: x * 1.0001
	var c1 []byte
	c1 = append(c1, 0x20, 0x00, 0x43)
	c1 = p4EncodeF32(c1, 1.0001)
	c1 = append(c1, 0x94, 0x0b)
	// func 2: x - 0.5
	var c2 []byte
	c2 = append(c2, 0x20, 0x00, 0x43)
	c2 = p4EncodeF32(c2, 0.5)
	c2 = append(c2, 0x93, 0x0b)
	// func 3: x + 0.25
	var c3 []byte
	c3 = append(c3, 0x20, 0x00, 0x43)
	c3 = p4EncodeF32(c3, 0.25)
	c3 = append(c3, 0x92, 0x0b)
	// func 4: (i32) -> i32: x + 1
	c4 := []byte{0x20, 0x00, 0x41, 0x01, 0x6a, 0x0b}

	// func 5: dispatch(n=0, x=1) with local i=2 (i32)
	var c5 []byte
	c5 = append(c5, 0x03, 0x40) // loop
	// x = call_indirect type 0 table 0 (x, i & 3)
	c5 = append(c5, 0x20, 0x01, 0x20, 0x02, 0x41, 0x03, 0x71, 0x11, 0x00, 0x00, 0x21, 0x01)
	// i = i + 1; br_if 0 (i < n)
	c5 = append(c5, 0x20, 0x02, 0x41, 0x01, 0x6a, 0x22, 0x02, 0x20, 0x00, 0x48, 0x0d, 0x00)
	c5 = append(c5, 0x0b, 0x20, 0x01, 0x0b)

	// func 6: call_slot(slot=0, x=1) -> call_indirect type 0 table 0 (x, slot)
	c6 := []byte{0x20, 0x01, 0x20, 0x00, 0x11, 0x00, 0x00, 0x0b}

	var codeSec []byte
	codeSec = p4EncodeU32(codeSec, 7)
	codeSec = append(codeSec, p4FuncBody(nil, c0)...)
	codeSec = append(codeSec, p4FuncBody(nil, c1)...)
	codeSec = append(codeSec, p4FuncBody(nil, c2)...)
	codeSec = append(codeSec, p4FuncBody(nil, c3)...)
	codeSec = append(codeSec, p4FuncBody(nil, c4)...)
	codeSec = append(codeSec, p4FuncBody([][2]uint32{{1, 0x7f}}, c5)...)
	codeSec = append(codeSec, p4FuncBody(nil, c6)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, p4Section(1, typeSec)...)
	mod = append(mod, p4Section(3, funcSec)...)
	mod = append(mod, p4Section(4, tableSec)...)
	mod = append(mod, p4Section(7, exportSec)...)
	mod = append(mod, p4Section(9, elemSec)...)
	mod = append(mod, p4Section(10, codeSec)...)
	return mod
}

func TestP4CallIndirectFloatRegABI(t *testing.T) {
	mod, err := wago.Compile(nil, buildP4VirtualDispatchWasm())
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	defer mod.Close()

	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate failed: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("dispatch", wago.I32(100), wago.F32(1.0))
	if err != nil {
		t.Fatalf("dispatch failed: %v", err)
	}
	want := float32(1.0)
	for i := 0; i < 100; i++ {
		switch i & 3 {
		case 0:
			want += 1.0
		case 1:
			want *= 1.0001
		case 2:
			want -= 0.5
		case 3:
			want += 0.25
		}
	}
	got := wago.AsF32(res[0])
	if math.Float32bits(got) != math.Float32bits(want) {
		t.Fatalf("dispatch(100, 1.0) = %v (0x%08x), want %v (0x%08x)",
			got, math.Float32bits(got), want, math.Float32bits(want))
	}

	// Verify wrong signature trap (slot 4)
	if _, err := inst.Invoke("call_slot", wago.I32(4), wago.F32(1.0)); err == nil {
		t.Fatalf("expected trap on wrong-signature slot 4")
	}
	// Verify null slot trap (slot 5)
	if _, err := inst.Invoke("call_slot", wago.I32(5), wago.F32(1.0)); err == nil {
		t.Fatalf("expected trap on null slot 5")
	}
	// Verify OOB trap (slot 6)
	if _, err := inst.Invoke("call_slot", wago.I32(6), wago.F32(1.0)); err == nil {
		t.Fatalf("expected trap on OOB slot 6")
	}
}
