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

func encodeLEBU32(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func encodeWasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = encodeLEBU32(out, uint32(len(payload)))
	return append(out, payload...)
}

func encodeWasmFunc(locals [][2]uint32, body []byte) []byte {
	var buf []byte
	buf = encodeLEBU32(buf, uint32(len(locals)))
	for _, l := range locals {
		buf = encodeLEBU32(buf, l[0])
		buf = append(buf, byte(l[1]))
	}
	buf = append(buf, body...)
	var out []byte
	out = encodeLEBU32(out, uint32(len(buf)))
	return append(out, buf...)
}

func appendF32Const(dst []byte, f float32) []byte {
	dst = append(dst, 0x43)
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], math.Float32bits(f))
	return append(dst, b[:]...)
}

// buildLiveFPCallerModule constructs a Wasm module where exported func 1 ("run")
// holds 16 live f32 locals (spanning s8..s14 and s16..s24 on arm64), calls
// integer-only func 0, and returns the sum of all 16 f32 locals.
func buildLiveFPCallerModule(helperLocals [][2]uint32, helperBody []byte) []byte {
	typeSec := []byte{
		2,
		0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> i32
		0x60, 1, 0x7f, 1, 0x7d, // type 1: (i32) -> f32
	}
	funcSec := []byte{2, 0, 1}
	memSec := []byte{1, 0x00, 1} // 1 page initial
	exportSec := []byte{1, 3, 'r', 'u', 'n', 0x00, 1}

	// func 1: param 0 = arg (i32), locals 1..16 = 16 f32 locals
	var caller []byte
	for k := 1; k <= 16; k++ {
		caller = appendF32Const(caller, float32(k))
		caller = append(caller, 0x21, byte(k)) // local.set k
	}
	// Call func 0 in a small loop (2 iterations) so FP locals are hot-pinned in V8..V24
	caller = append(caller, 0x03, 0x40) // loop
	caller = append(caller, 0x20, 0x00, 0x10, 0x00, 0x1a)
	for k := 1; k <= 16; k++ {
		caller = append(caller, 0x20, byte(k))
		caller = appendF32Const(caller, 0.5)
		caller = append(caller, 0x92, 0x21, byte(k)) // f32.add; local.set k
	}
	caller = append(caller, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00)
	caller = append(caller, 0x0b) // end loop
	// Sum all 16 f32 locals:
	// Initial sum = 1+2+...+16 = 136; after 2 iterations adding 0.5 each -> +16.0 = 152.0
	caller = append(caller, 0x20, 0x01)
	for k := 2; k <= 16; k++ {
		caller = append(caller, 0x20, byte(k), 0x92)
	}
	caller = append(caller, 0x0b)

	var codeSec []byte
	codeSec = encodeLEBU32(codeSec, 2)
	codeSec = append(codeSec, encodeWasmFunc(helperLocals, helperBody)...)
	codeSec = append(codeSec, encodeWasmFunc([][2]uint32{{16, 0x7d}}, caller)...)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	mod = append(mod, encodeWasmSection(1, typeSec)...)
	mod = append(mod, encodeWasmSection(3, funcSec)...)
	mod = append(mod, encodeWasmSection(5, memSec)...)
	mod = append(mod, encodeWasmSection(7, exportSec)...)
	mod = append(mod, encodeWasmSection(10, codeSec)...)
	return mod
}

func TestR2P0CalleePreservesFPRegressions(t *testing.T) {
	const wantSum float32 = 152.0 // sum(1..16) + 2*16*0.5

	runCase := func(t *testing.T, mod []byte, cfg *wago.RuntimeConfig) {
		t.Helper()
		cm, err := wago.CompileWithConfig(cfg, mod)
		if err != nil {
			t.Fatalf("CompileWithConfig: %v", err)
		}
		defer cm.Close()
		ins, err := wago.Instantiate(cm, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		defer ins.Close()
		res, err := ins.Invoke("run", wago.I32(2))
		if err != nil {
			t.Fatalf("Invoke(run): %v", err)
		}
		got := wago.AsF32(res[0])
		if got != wantSum {
			t.Fatalf("caller FP locals corrupted across integer callee: got %v, want %v", got, wantSum)
		}
	}

	t.Run("MemoryGrowClobbersFP", func(t *testing.T) {
		// Integer callee executes memory.grow(1) (calls Go runtime -> clobbers V0..V31).
		helper := []byte{
			0x41, 0x01, // i32.const 1
			0x40, 0x00, // memory.grow 0
			0x0b,
		}
		mod := buildLiveFPCallerModule(nil, helper)
		runCase(t, mod, wago.NewRuntimeConfig())
	})

	t.Run("LazyCompiledCalleeClobbersFP", func(t *testing.T) {
		// Loop-free >48B integer callee compiled lazily (first call hits lazy stub -> Go runtime).
		var helper []byte
		helper = append(helper, 0x20, 0x00)
		for i := 0; i < 16; i++ {
			helper = append(helper, 0x41, byte(i+3), 0x6c, 0x41, byte(i+7), 0x73)
		}
		helper = append(helper, 0x0b)
		mod := buildLiveFPCallerModule(nil, helper)
		runCase(t, mod, wago.NewRuntimeConfig().WithLazyCompilation(true))
	})

	t.Run("NEONAutoVectorizedIntegerLoop", func(t *testing.T) {
		// Integer callee with a const-fill loop over 1024 bytes (eligible for NEON auto-vectorization).
		// local 0 = arg (i32), local 1 = ptr (i32)
		helper := []byte{
			0x41, 0x00, 0x21, 0x01, // ptr = 0
			0x03, 0x40, // loop
			0x20, 0x01, 0x41, 0x5a, 0x3a, 0x00, 0x00, // i32.store8 [ptr], 0x5a
			0x20, 0x01, 0x41, 0x01, 0x6a, 0x22, 0x01, // ptr = ptr + 1
			0x41, 0x80, 0x08, 0x49, // ptr < 1024
			0x0d, 0x00, // br_if 0
			0x0b,       // end loop
			0x20, 0x01, // return ptr
			0x0b,
		}
		mod := buildLiveFPCallerModule([][2]uint32{{1, 0x7f}}, helper)
		runCase(t, mod, wago.NewRuntimeConfig())
	})
}
