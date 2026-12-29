// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"errors"
	"os"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func buildModuleWasm(types, funcs, memories, globals, bodies [][]byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	appendSec := func(id byte, items [][]byte) {
		if len(items) == 0 {
			return
		}
		var sec []byte
		sec = append(sec, byte(len(items)))
		for _, it := range items {
			sec = append(sec, it...)
		}
		out = append(out, id)
		// LEB128 length (supports up to 16383 bytes)
		n := len(sec)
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
		out = append(out, sec...)
	}
	appendSec(1, types)
	appendSec(3, funcs)
	appendSec(5, memories)
	appendSec(6, globals)
	var codeItems [][]byte
	for _, b := range bodies {
		var item []byte
		n := len(b)
		for {
			by := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				by |= 0x80
			}
			item = append(item, by)
			if n == 0 {
				break
			}
		}
		item = append(item, b...)
		codeItems = append(codeItems, item)
	}
	appendSec(10, codeItems)
	return out
}

func buildFuncForTest(t *testing.T, target *Target, m *wasm.Module, funcIdx int, allowInline bool) (*Func, error) {
	t.Helper()
	ft, ok := m.LocalFuncType(funcIdx)
	if !ok {
		t.Fatalf("missing func type for %d", funcIdx)
	}
	var localTypes []MachineType
	for _, pt := range ft.Params {
		localTypes = append(localTypes, MachineTypeOf(pt))
	}
	for _, lr := range m.Code[funcIdx].Locals.Runs {
		mt := MachineTypeOf(lr.Type)
		for range lr.Count {
			localTypes = append(localTypes, mt)
		}
	}
	return Build(&BuildConfig{
		Target:        target,
		Module:        m,
		FuncIdx:       funcIdx,
		FuncType:      ft,
		LocalTypes:    localTypes,
		Body:          m.Code[funcIdx].BodyBytes,
		AllowInline:   allowInline,
		RegABIEnabled: true,
		InHotCaller:   true,
	})
}

func TestBuildAcrossAllTargetsAndVerify(t *testing.T) {
	// Type 0: (i32) -> i32
	t0 := []byte{0x60, 0x01, 0x7f, 0x01, 0x7f}
	// Type 1: (i32, i32) -> i32
	t1 := []byte{0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f}

	// Func 0: leaf helper (a, b) -> a*3 + b
	f0 := []byte{
		0x00,                   // 0 locals
		0x20, 0x00, 0x41, 0x03, // local.get 0; i32.const 3
		0x6c,             // i32.mul
		0x20, 0x01, 0x6a, // local.get 1; i32.add
		0x0b, // end
	}

	// Func 1: counted loop calling leaf helper + memory load/store + if/else + br_table
	// (n i32) -> i32, locals: (sum i32, i i32)
	f1 := []byte{
		0x01, 0x02, 0x7f, // 2 i32 locals (local 1 = sum, local 2 = i)
		0x02, 0x40, // block
		0x03, 0x40, //   loop
		0x20, 0x02, 0x20, 0x00, 0x4f, // i >=u n
		0x0d, 0x01, //     br_if 1 (exit block)
		// if (i & 1) { sum = call f0(sum, load(i<<2)) } else { store(i<<2, sum); sum += i }
		0x20, 0x02, 0x41, 0x01, 0x71, // i & 1
		0x04, 0x40, //     if
		0x20, 0x01, //       sum
		0x20, 0x02, 0x41, 0x02, 0x74, // i << 2
		0x28, 0x02, 0x00, //       i32.load
		0x10, 0x00, //       call 0 (inlined!)
		0x21, 0x01, //       local.set sum
		0x05,                         //     else
		0x20, 0x02, 0x41, 0x02, 0x74, // i << 2
		0x20, 0x01, //       sum
		0x36, 0x02, 0x00, //       i32.store
		0x20, 0x01, 0x20, 0x02, 0x6a, 0x21, 0x01, // sum += i
		0x0b,                                     //     end if
		0x20, 0x02, 0x41, 0x01, 0x6a, 0x21, 0x02, // i++
		0x0c, 0x00, //     br 0 (loop)
		0x0b, //   end loop
		0x0b, // end block
		// br_table dispatch on sum & 3
		0x02, 0x40, 0x02, 0x40,
		0x20, 0x01, 0x0e, 0x02, 0x00, 0x01, 0x01, // br_table [0, 1] default 1
		0x0b,
		0x20, 0x01, 0x41, 0x07, 0x73, 0x21, 0x01, // sum ^= 7
		0x0b,
		0x20, 0x01, // return sum
		0x0b,
	}

	raw := buildModuleWasm(
		[][]byte{t0, t1},
		[][]byte{{0x01}, {0x00}},
		[][]byte{{0x00, 0x01}}, // 1 page memory
		nil,
		[][]byte{f0, f1},
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("ParseModule: %v", err)
	}

	targets := []*Target{&TargetAMD64, &TargetARM64, &TargetRISCV64}
	for _, tgt := range targets {
		for _, allowInline := range []bool{false, true} {
			for fIdx := range m.Code {
				fn, err := buildFuncForTest(t, tgt, m, fIdx, allowInline)
				if err != nil {
					t.Fatalf("target=%s func=%d inline=%v: Build failed: %v", tgt.Arch, fIdx, allowInline, err)
				}
				fn.ComputeRPO()
				if err := fn.Verify(); err != nil {
					t.Fatalf("target=%s func=%d inline=%v: Verify failed:\n%s\nerr=%v", tgt.Arch, fIdx, allowInline, fn.String(), err)
				}
				if fIdx == 1 {
					if !fn.HasAnyLoop {
						t.Fatalf("target=%s: expected HasAnyLoop=true on loop func", tgt.Arch)
					}
					if allowInline && fn.HasAnyCall {
						t.Fatalf("target=%s: expected leaf helper f0 to be inlined into f1", tgt.Arch)
					}
					if !allowInline && !fn.HasAnyCall {
						t.Fatalf("target=%s: expected HasAnyCall=true when inlining disabled", tgt.Arch)
					}
				}
				ReleaseFunc(fn)
			}
		}
	}
}

func TestBuildV128TargetGating(t *testing.T) {
	// () -> i32 using a v128.const + i32x4.extract_lane 0
	t0 := []byte{0x60, 0x00, 0x01, 0x7f}
	body := []byte{
		0x00, // 0 locals
		0xfd, 0x0c,
		42, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, // v128.const
		0xfd, 0x1b, 0x00, // i32x4.extract_lane 0
		0x0b,
	}
	raw := buildModuleWasm([][]byte{t0}, [][]byte{{0x00}}, nil, nil, [][]byte{body})
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("ParseModule: %v", err)
	}

	// ARM64 and AMD64 support V128
	for _, tgt := range []*Target{&TargetARM64, &TargetAMD64} {
		fn, err := buildFuncForTest(t, tgt, m, 0, false)
		if err != nil {
			t.Fatalf("%s V128 Build failed: %v", tgt.Arch, err)
		}
		if !fn.HasV128 {
			t.Fatalf("expected HasV128=true on %s", tgt.Arch)
		}
		fn.ComputeRPO()
		if err := fn.Verify(); err != nil {
			t.Fatalf("%s V128 Verify failed: %v\n%s", tgt.Arch, err, fn.String())
		}
		ReleaseFunc(fn)
	}

	// RISCV64 currently gates V128 -> ErrFallback
	if fn, err := buildFuncForTest(t, &TargetRISCV64, m, 0, false); !errors.Is(err, ErrFallback) {
		if fn != nil {
			ReleaseFunc(fn)
		}
		t.Fatalf("target=riscv64: expected ErrFallback for V128, got err=%v", err)
	}
}

func TestBuildRealCorpusFunctionsVerify(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../corpus/workloads/applications/sqlite3/sqlite3.wasm")
	if err != nil {
		t.Skipf("sqlite3 corpus fixture not present: %v", err)
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule(sqlite3): %v", err)
	}
	reuse := AcquireFunc()
	defer ReleaseFunc(reuse)
	for _, tgt := range []*Target{&TargetAMD64, &TargetARM64, &TargetRISCV64} {
		built := 0
		for i := range m.Code {
			if built >= 250 {
				break
			}
			ft, ok := m.LocalFuncType(i)
			if !ok {
				continue
			}
			var localTypes []MachineType
			for _, pt := range ft.Params {
				localTypes = append(localTypes, MachineTypeOf(pt))
			}
			for _, lr := range m.Code[i].Locals.Runs {
				mt := MachineTypeOf(lr.Type)
				for range lr.Count {
					localTypes = append(localTypes, mt)
				}
			}
			fn, err := Build(&BuildConfig{
				Target:        tgt,
				Module:        m,
				FuncIdx:       i,
				FuncType:      ft,
				LocalTypes:    localTypes,
				Body:          m.Code[i].BodyBytes,
				AllowInline:   true,
				RegABIEnabled: true,
				Reuse:         reuse,
			})
			if err != nil {
				continue
			}
			fn.ComputeRPO()
			if err := fn.Verify(); err != nil {
				t.Fatalf("sqlite3 target=%s func=%d Verify failed: %v", tgt.Arch, i, err)
			}
			built++
		}
		if built < 100 {
			t.Fatalf("target=%s: expected >= 100 built sqlite3 functions, got %d", tgt.Arch, built)
		}
		t.Logf("target=%s: built & verified %d sqlite3 functions with zero errors", tgt.Arch, built)
	}
}
