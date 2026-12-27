// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !tinygo

package riscv64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func buildTestRV64Module(t *testing.T, params, results []byte, localDecls []byte, body []byte, withMem bool) (*wasm.Module, *wasm.CompType) {
	t.Helper()
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	appendSec := func(id byte, payload []byte) {
		out = append(out, id)
		n := len(payload)
		for {
			b := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				b |= 0x80
			}
			out = append(out, b)
			if n == 0 {
				break
			}
		}
		out = append(out, payload...)
	}
	// Type section: 1 func type
	typeSec := []byte{0x01, 0x60, byte(len(params))}
	typeSec = append(typeSec, params...)
	typeSec = append(typeSec, byte(len(results)))
	typeSec = append(typeSec, results...)
	appendSec(1, typeSec)
	// Function section: 1 func of type 0
	appendSec(3, []byte{0x01, 0x00})
	// Optional Memory section: 1 memory, min 1 page
	if withMem {
		appendSec(5, []byte{0x01, 0x00, 0x01})
	}
	// Code section: 1 body
	fnBody := make([]byte, 0, len(localDecls)+len(body))
	fnBody = append(fnBody, localDecls...)
	fnBody = append(fnBody, body...)
	codeSec := []byte{0x01}
	n := len(fnBody)
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n != 0 {
			b |= 0x80
		}
		codeSec = append(codeSec, b)
		if n == 0 {
			break
		}
	}
	codeSec = append(codeSec, fnBody...)
	appendSec(10, codeSec)

	m, err := wasm.DecodeModule(out)
	if err != nil {
		t.Fatalf("wasm.Decode failed: %v", err)
	}
	ft, ok := m.LocalFuncType(0)
	if !ok {
		t.Fatal("missing LocalFuncType(0)")
	}
	return m, ft
}

func TestT2RV64ScalarLoopCompilation(t *testing.T) {
	// Sum 0..n-1: (param i32) (result i32) (local i32 i32)
	body := []byte{
		0x03, 0x40, // loop
		0x20, 0x01, // local.get 1 (sum)
		0x20, 0x02, // local.get 2 (i)
		0x6a,       // i32.add
		0x21, 0x01, // local.set 1
		0x20, 0x02, // local.get 2
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x22, 0x02, // local.tee 2
		0x20, 0x00, // local.get 0 (n)
		0x49,       // i32.lt_u
		0x0d, 0x00, // br_if 0
		0x0b,       // end loop
		0x20, 0x01, // local.get 1
		0x0b, // end func
	}
	m, ft := buildTestRV64Module(t, []byte{0x7f}, []byte{0x7f}, []byte{0x01, 0x02, 0x7f}, body, false)
	code, info, ok, err := tryCompileT2RV64(m, 0, &m.Code[0], ft, emissionMode{production: true}, false, false)
	if err != nil {
		t.Fatalf("tryCompileT2RV64 failed: %v", err)
	}
	if !ok {
		t.Fatal("expected scalar sum loop to compile via shared t2/ RV64 backend")
	}
	if len(code) == 0 || len(code)%4 != 0 {
		t.Fatalf("invalid RV64 code length: %d", len(code))
	}
	if info.Params != 1 || info.Results != 1 {
		t.Fatalf("unexpected FunctionInfo: %+v", info)
	}
}

func TestT2RV64FloatAndMemCompilation(t *testing.T) {
	// f64.add(f64.load(p), f64.load(p+8))
	body := []byte{
		0x20, 0x00, // local.get 0
		0x2b, 0x03, 0x00, // f64.load align=3 offset=0
		0x20, 0x00, // local.get 0
		0x2b, 0x03, 0x08, // f64.load align=3 offset=8
		0xa0, // f64.add
		0x0b, // end
	}
	m, ft := buildTestRV64Module(t, []byte{0x7f}, []byte{0x7c}, []byte{0x00}, body, true)
	code, _, ok, err := tryCompileT2RV64(m, 0, &m.Code[0], ft, emissionMode{production: true, elideBounds: false}, false, false)
	if err != nil || !ok || len(code) == 0 {
		t.Fatalf("expected float+mem function to compile via t2 RV64: ok=%v err=%v len=%d", ok, err, len(code))
	}
}

func TestT2RV64VecPlanRVVFillEmission(t *testing.T) {
	// Byte fill loop: for i = 0; i < n; i++ { mem[dst+i] = val }
	// (param dst i32, val i32, n i32) (local i i32)
	body := []byte{
		0x03, 0x40, // loop
		0x20, 0x00, // local.get 0 (dst)
		0x20, 0x03, // local.get 3 (i)
		0x6a,             // i32.add
		0x20, 0x01,       // local.get 1 (val)
		0x3a, 0x00, 0x00, // i32.store8 align=0 offset=0
		0x20, 0x03, // local.get 3 (i)
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x22, 0x03, // local.tee 3
		0x20, 0x02, // local.get 2 (n)
		0x49,       // i32.lt_u
		0x0d, 0x00, // br_if 0
		0x0b, // end loop
		0x0b, // end func
	}
	m, ft := buildTestRV64Module(t, []byte{0x7f, 0x7f, 0x7f}, nil, []byte{0x01, 0x01, 0x7f}, body, true)
	ir, err := t2.Build(&t2.BuildConfig{
		Target:     &t2.TargetRISCV64,
		Module:     m,
		FuncIdx:    0,
		FuncType:   ft,
		LocalTypes: []t2.MachineType{t2.MtI32, t2.MtI32, t2.MtI32, t2.MtI32},
		Body:       m.Code[0].BodyBytes,
	})
	if err != nil {
		t.Fatalf("t2.Build failed: %v", err)
	}
	defer t2.ReleaseFunc(ir)
	if err := ir.Optimize(&t2.OptimizeConfig{
		Module:       m,
		FuncIdx:      0,
		BodyLen:      len(m.Code[0].BodyBytes),
		GuardMode:    true,
		SmallModule:  true,
		VerifyPasses: true,
	}); err != nil {
		t.Fatalf("ir.Optimize failed: %v", err)
	}
	// Verify shared VecPlan matched the fill loop on TargetRISCV64.
	foundVecFill := false
	for _, bid := range ir.RPO {
		if vp := ir.VecPlanFor(bid); vp != nil && vp.Kind == t2.VecFill {
			foundVecFill = true
			break
		}
	}
	if !foundVecFill {
		t.Fatal("expected shared t2.MatchVecPlans to attach a VecFill plan for TargetRISCV64")
	}

	code, _, err := emitT2RV64Function(m, ft, ir, []bool{false, false, false}, emissionMode{production: true, elideBounds: true}, true)
	if err != nil {
		t.Fatalf("emitT2RV64Function(rvv=true) failed: %v", err)
	}
	// Verify emitted RV64 machine code contains OP-V (0x57) vsetvli + vse8.v (0x27, width=0).
	sawVsetvli := false
	sawVse8 := false
	for off := 0; off+4 <= len(code); off += 4 {
		w := binary.LittleEndian.Uint32(code[off:])
		if w&0x7f == 0x57 && (w>>12)&0x7 == 7 {
			sawVsetvli = true
		}
		if w&0x7f == 0x27 && (w>>12)&0x7 == 0 && (w>>25)&1 == 1 {
			sawVse8 = true
		}
	}
	if !sawVsetvli || !sawVse8 {
		t.Fatalf("expected RVV 1.0 instructions in emitted code: vsetvli=%v vse8=%v (len=%d)", sawVsetvli, sawVse8, len(code))
	}
}
