// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
	"context"
	"errors"
	goruntime "runtime"
	"sync"
	"testing"
)

// bhSec builds a Wasm binary section (id + leb(len) + payload).
func bhSec(id byte, payload ...byte) []byte {
	out := []byte{id}
	out = appendBHULEB(out, uint32(len(payload)))
	return append(out, payload...)
}

func appendBHULEB(dst []byte, v uint32) []byte {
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

func bhMod(sections ...[]byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

func bhFuncBody(locals []byte, body []byte) []byte {
	var fb []byte
	fb = append(fb, locals...)
	fb = append(fb, body...)
	fb = append(fb, 0x0b)
	var out []byte
	out = appendBHULEB(out, uint32(len(fb)))
	return append(out, fb...)
}

func TestGCBugHuntRegressions(t *testing.T) {
	gcFeats := CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences |
		CoreFeatureTailCall | CoreFeatureBulkMemoryOperations | CoreFeatureSIMD

	// 1. Batch 2: array.new on (array (mut v128)) must initialize all 16 bytes of every element.
	t.Run("ArrayNewV128Init", func(t *testing.T) {
		// type 0: (array (mut v128)) = 0x5e 0x7b 0x01
		// type 1: (func (result i32))
		typeSec := bhSec(1, 2,
			0x5e, 0x7b, 0x01,
			0x60, 0, 1, 0x7f,
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		// v128.const (1..16); i32.const 4; array.new 0; i32.const 3; array.get 0; i64x2.extract_lane 1; i32.wrap_i64
		body := []byte{
			0xfd, 0x0c, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
			0x41, 4,
			0xfb, 0x06, 0, // array.new 0
			0x41, 3,
			0xfb, 0x0b, 0, // array.get 0
			0xfd, 0x1d, 1, // i64x2.extract_lane 1 -> bytes 9..16 (LE: 0x100f0e0d0c0b0a09)
			0xa7, // i32.wrap_i64 -> 0x0c0b0a09
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run")
				if err != nil {
					t.Fatalf("invoke failed: %v", err)
				}
				if got := uint32(res[0]); got != 0x0c0b0a09 {
					t.Fatalf("got 0x%08x, want 0x0c0b0a09", got)
				}
			})
		}
	})

	// 2. Batch 2: table.fill / table.grow on GC ref table must mark DirtyGlobals so
	// nursery objects stored in tables survive LeaveNativeCleanBoundary + subsequent allocs.
	t.Run("TableFillAndGrowDirtyGlobals", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (func (param i32) (result i32))
		// type 2: (func (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 1, 0x7f, 0x00,
			0x60, 1, 0x7f, 1, 0x7f,
			0x60, 0, 1, 0x7f,
		)
		funcSec := bhSec(3, 2, 1, 2)
		// table 0: (table 4 (ref null 0))
		tableSec := bhSec(4, 1, 0x63, 0, 0x00, 4)
		expSec := bhSec(7, 2,
			4, 'f', 'i', 'l', 'l', 0, 0,
			4, 'r', 'e', 'a', 'd', 0, 1,
		)
		// fill(v): table.fill 0 (dst=0, val=struct.new 0 (v), n=4); table.grow 0 (struct.new 0 (v+1), 2); return
		fillBody := []byte{
			0x41, 0,
			0x20, 0, 0xfb, 0x00, 0,
			0x41, 4,
			0xfc, 17, 0, // table.fill 0
			0x20, 0, 0x41, 1, 0x6a, 0xfb, 0x00, 0,
			0x41, 2,
			0xfc, 15, 0, // table.grow 0
		}
		// read(): sum of table[3].f0 + table[5].f0
		readBody := []byte{
			0x41, 3, 0x25, 0, 0xfb, 0x02, 0, 0,
			0x41, 5, 0x25, 0, 0xfb, 0x02, 0, 0,
			0x6a,
		}
		codePayload := []byte{2}
		codePayload = append(codePayload, bhFuncBody([]byte{0}, fillBody)...)
		codePayload = append(codePayload, bhFuncBody([]byte{0}, readBody)...)
		mod := bhMod(typeSec, funcSec, tableSec, expSec, bhSec(10, codePayload...))
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				if _, err := inst.Invoke("fill", 100); err != nil {
					t.Fatalf("fill failed: %v", err)
				}
				res, err := inst.Invoke("read")
				if err != nil {
					t.Fatalf("read failed: %v", err)
				}
				if got := int32(res[0]); got != 201 {
					t.Fatalf("got %d, want 201", got)
				}
			})
		}
	})

	// 3. Batch 2: call_indirect through funcref table into a loop-free GC-allocating callee
	// must NOT be misclassified as pureNoGC by wasmBodyLeafKind.
	t.Run("CallIndirectIntoGCAlloc", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (func (param i32) (result i32))
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x7f, 0x00,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 2, 1, 1)
		tableSec := bhSec(4, 1, 0x70, 0x00, 1) // 1 funcref table
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 1)
		elemSec := bhSec(9, 1, 0, 0x41, 0, 0x0b, 1, 0) // table[0] = func 0
		// func 0: struct.new 0 (p0); struct.get 0 0
		f0 := []byte{0x20, 0, 0xfb, 0x00, 0, 0xfb, 0x02, 0, 0}
		// func 1 (run): call_indirect type 1 table 0 (p0, idx=0)
		f1 := []byte{0x20, 0, 0x41, 0, 0x11, 1, 0}
		codePayload := []byte{2}
		codePayload = append(codePayload, bhFuncBody([]byte{0}, f0)...)
		codePayload = append(codePayload, bhFuncBody([]byte{0}, f1)...)
		mod := bhMod(typeSec, funcSec, tableSec, expSec, elemSec, bhSec(10, codePayload...))
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				for i := int32(1); i <= 32; i++ {
					res, err := inst.Invoke("run", uint64(uint32(i*7)))
					if err != nil {
						t.Fatalf("iter %d invoke failed: %v", i, err)
					}
					if got := int32(res[0]); got != i*7 {
						t.Fatalf("iter %d: got %d, want %d", i, got, i*7)
					}
				}
			})
		}
	})

	// 4. Batch 5: array.new_elem with len == 0 must not clobber HeaderWord+Length.
	t.Run("ArrayNewElemZeroLen", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (array (mut (ref null 0)))
		// type 2: (func (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 1, 0x7f, 0x00,
			0x5e, 0x63, 0, 0x01,
			0x60, 0, 1, 0x7f,
		)
		funcSec := bhSec(3, 1, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		// passive elem seg 0 of type (ref null 0) with 1 null entry: flags=5, reftype=(0x63 0), count=1, expr=(ref.null 0; end)
		elemSec := bhSec(9, 1, 5, 0x63, 0, 1, 0xd0, 0, 0x0b)
		// array.new_elem 1 0 (off=0, len=0); array.len; (plus ref.test (ref 1) to verify intact header!)
		body := []byte{
			0x41, 0, 0x41, 0,
			0xfb, 0x0a, 1, 0, // array.new_elem 1 0
			0x22, 0, // local.tee 0
			0xfb, 0x0f, // array.len -> 0
			0x20, 0,
			0xfb, 0x14, 1, // ref.test (ref 1) -> 1 (header MUST be intact!)
			0x6a, // 0 + 1 == 1
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{1, 1, 0x63, 1}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, elemSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run")
				if err != nil {
					t.Fatalf("invoke failed: %v", err)
				}
				if got := int32(res[0]); got != 1 {
					t.Fatalf("got %d, want 1 (header or len corrupted on zero-len array.new_elem)", got)
				}
			})
		}
	})

	// 5. Batch 3: Leaf function with traced-ref struct.set triggering SATB flush must preserve LR,
	// and cold alloc stub must preserve >8 live f64 values (V16..V30).
	t.Run("RailIRLeafRefBarrierAndColdFPRegs", func(t *testing.T) {
		// type 0: (struct (field (mut (ref null 0))) (field f64))
		// type 1: (func (param (ref null 0) (ref null 0)))  -- leaf ref-barrier setter
		// type 2: (func (param i32) (result i32))          -- driver with 12 live f64s across allocs + setter
		typeSec := bhSec(1, 3,
			0x5f, 2, 0x63, 0, 0x01, 0x7c, 0x00,
			0x60, 2, 0x63, 0, 0x63, 0, 0,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 1)
		// func 0 (leaf): local.get 0; local.get 1; struct.set 0 0
		f0 := []byte{0x20, 0, 0x20, 1, 0xfb, 0x05, 0, 0}
		// func 1 (driver): hold 10 f64 locals live across a loop of 4096 struct.new + leaf struct.set calls,
		// then sum the 10 f64 locals (must equal 1+2+...+10 = 55) to verify V16..V30 were preserved!
		var f1 []byte
		// locals: 1..10 = f64 (10), 11 = (ref null 0), 12 = i32 (counter)
		for k := 1; k <= 10; k++ {
			f1 = append(f1, 0x41, byte(k), 0xb7, 0x21, byte(k)) // f64.convert_i32_s(k); local.set k
		}
		// root = struct.new 0 (null, 0.0)
		f1 = append(f1, 0xd0, 0, 0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0xfb, 0x00, 0, 0x21, 11)
		// loop: allocate node, call leaf setter(root, node), inc counter until counter == param0
		f1 = append(f1,
			0x03, 0x40,
			0x20, 11,
			0xd0, 0, 0x20, 1, 0xfb, 0x00, 0,
			0x10, 0, // call leaf setter
			0x20, 12, 0x41, 1, 0x6a, 0x22, 12,
			0x20, 0, 0x48, 0x0d, 0,
			0x0b,
		)
		// sum f64 locals 1..10 and convert to i32
		f1 = append(f1, 0x20, 1)
		for k := 2; k <= 10; k++ {
			f1 = append(f1, 0x20, byte(k), 0xa0) // f64.add
		}
		f1 = append(f1, 0xaa) // i32.trunc_f64_s
		codePayload := []byte{2}
		codePayload = append(codePayload, bhFuncBody([]byte{0}, f0)...)
		codePayload = append(codePayload, bhFuncBody([]byte{3, 10, 0x7c, 1, 0x63, 0, 1, 0x7f}, f1)...)
		mod := bhMod(typeSec, funcSec, expSec, bhSec(10, codePayload...))
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run", 4000)
				if err != nil {
					t.Fatalf("invoke failed: %v", err)
				}
				if got := int32(res[0]); got != 55 {
					t.Fatalf("got %d, want 55 (FP regs clobbered across cold stub)", got)
				}
			})
		}
	})

	// 6. Closed-world GC compilation must tolerate tables with nil Init.
	t.Run("ClosedWorldTagSubtypesNilTableInit", func(t *testing.T) {
		// type 0: (sub (struct (field i32)))
		// type 1: (sub final 0 (struct (field i32) (field i32)))
		// type 2: (func (result i32))
		typeSec := bhSec(1, 3,
			0x50, 0, 0x5f, 1, 0x7f, 0x00,
			0x4f, 1, 0, 0x5f, 2, 0x7f, 0x00, 0x7f, 0x00,
			0x60, 0, 1, 0x7f,
		)
		funcSec := bhSec(3, 1, 2)
		// table 0: (table 1 funcref) with NO init expr (m.Tables[0].Init == nil)
		tableSec := bhSec(4, 1, 0x70, 0x00, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		// struct.new 1 (7, 42); struct.get 0 0
		body := []byte{0x41, 7, 0x41, 42, 0xfb, 0x00, 1, 0xfb, 0x02, 0, 0}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, body)...)...)
		mod := bhMod(typeSec, funcSec, tableSec, expSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run")
				if err != nil {
					t.Fatalf("invoke failed: %v", err)
				}
				if got := int32(res[0]); got != 7 {
					t.Fatalf("got %d, want 7", got)
				}
			})
		}
	})

	// 7. Bounds-check elimination must not assume pre-block guards survive
	// locals incremented inside a plain block (where a second increment overflows
	// to INT_MIN and must still fail the unsigned bounds check).
	t.Run("BCEBlockWriteDropsGuard", func(t *testing.T) {
		// type 0: (struct (field (mut i32)))
		// type 1: (func (param $len i32) (result i32))
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x7f, 0x01,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		// locals: 1=$i (i32), 2=$b (ref null 0)
		// $b = struct.new 0 (0)
		// $i = 2147483646 (0x7ffffffe -> SLEB: fe ff ff ff 07)
		// block $exit
		//   br_if $exit (i32.ge_s $i $len)
		//   block
		//     $i = i32.add $i 1
		//   end
		//   $i = i32.add $i 1
		//   br_if $exit (i32.ge_s $i $len)
		//   if (i32.ge_u $i $len) { unreachable }
		//   return i32.add $i (struct.get 0 0 $b)
		// end
		// i32.const -1
		body := []byte{
			0x41, 0, 0xfb, 0x00, 0, 0x21, 2,
			0x41, 0xfe, 0xff, 0xff, 0xff, 0x07, 0x21, 1,
			0x02, 0x40,
			0x20, 1, 0x20, 0, 0x4e, 0x0d, 0,
			0x02, 0x40,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0b,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x20, 1, 0x20, 0, 0x4e, 0x0d, 0,
			0x20, 1, 0x20, 0, 0x4f, 0x04, 0x40, 0x00, 0x0b,
			0x20, 1, 0x20, 2, 0xfb, 0x02, 0, 0, 0x6a, 0x0f,
			0x0b,
			0x41, 0x7f,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{2, 1, 0x7f, 1, 0x63, 0}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run", 2147483647)
				if err == nil {
					t.Fatalf("expected unreachable trap on overflowed index, got %d", int32(res[0]))
				}
			})
		}
	})

	// 8. RailIR-GC exact liveness at allocation safepoints: a ref param dead in
	// the `then` branch (live only in `else`) must not be listed in the `then`
	// branch's `struct.new` safepoint map, even when regalloc coalesces the
	// branch result into the dead param's register.
	t.Run("RailIRDeadRefHoleSafepoint", func(t *testing.T) {
		// type 0: (struct (field i32) (field (mut (ref null 0))) (field (mut (ref null 0))))
		// type 1: (func (param (ref null 0) i32) (result (ref 0)))
		// type 2: (func (param i32) (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 3, 0x7f, 0x00, 0x63, 0, 0x01, 0x63, 0, 0x01,
			0x60, 2, 0x63, 0, 0x7f, 1, 0x64, 0,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 1)
		// func 0 ($ins): if (ref.is_null $p0) { struct.new 0 ($p1, null, null) } else { ... recursive insert ... }
		insBody := []byte{
			0x20, 0, 0xd1, // local.get 0; ref.is_null
			0x04, 0x64, 0, // if (result (ref 0))
			0x20, 1, 0xd0, 0, 0xd0, 0, 0xfb, 0x00, 0, // struct.new 0 (p1, null, null)
			0x05,                   // else
			0x20, 0, 0xd4, 0x22, 2, // local.get 0; ref.as_non_null; local.tee 2
			0x20, 2, 0xfb, 0x02, 0, 1, // local.get 2; struct.get 0 1
			0x20, 1, 0x10, 0, // local.get 1; call 0
			0xfb, 0x05, 0, 1, // struct.set 0 1
			0x20, 2, // local.get 2
			0x0b, // end
		}
		// func 1 ($run): insert $n elements into a chain, forcing multiple 32 KiB nursery refills
		runBody := []byte{
			0x03, 0x40, // loop
			0x20, 1, 0x20, 0, 0x48, // i < n
			0x04, 0x40, // if
			0x20, 2, 0x20, 1, 0x10, 0, 0x21, 2, // root = ins(root, i)
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1, // i++
			0x0c, 1, // br loop
			0x0b,                            // end if
			0x0b,                            // end loop
			0x20, 2, 0xd4, 0xfb, 0x02, 0, 0, // root.0
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{1, 1, 0x64, 0}, insBody)...),
			bhFuncBody([]byte{2, 1, 0x7f, 1, 0x63, 0}, runBody)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				// 2000 nodes * 24 B = 48 KiB > 32 KiB chunk (forces brLimit cold alloc)
				for iter := 0; iter < 5; iter++ {
					res, err := inst.Invoke("run", 200)
					if err != nil {
						t.Fatalf("iter %d failed: %v", iter, err)
					}
					if int32(res[0]) != 0 {
						t.Fatalf("iter %d: got %d, want 0", iter, int32(res[0]))
					}
				}
			})
		}
	})

	// 9. SATB flush helper ID (44) must not collide with gcArrayReserveDeadBatch (43)
	// and must flush the local SATB buffer without requesting an allocation safepoint
	// when >1024 ref writes occur during an active incremental/concurrent major cycle.
	t.Run("SATBFlushDuringMajorCycle", func(t *testing.T) {
		// type 0: (struct (field (mut (ref null 0))) (field i32))
		// type 1: (array (mut (ref null 0)))
		// type 2: (func (param i32) (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 2, 0x63, 0, 0x01, 0x7f, 0x00,
			0x5e, 0x63, 0, 0x01,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 1, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		// Retain a 2048-elem ref array in local 1, churn allocations to trigger major
		// GC while overwriting all 2048 ref slots repeatedly (>2048 SATB entries).
		// locals: 0=n(i32), 1=arr(ref null 1), 2=i(i32), 3=tmp(ref null 0), 4=acc(i32)
		body := []byte{
			0xd0, 0, 0x41, 0x80, 0x10, 0xfb, 0x06, 1, 0x21, 1, // arr = array.new 1 (null, 2048)
			0x03, 0x40, // loop
			0x20, 2, 0x20, 0, 0x48, // i < n
			0x04, 0x40, // if
			0x20, 3, 0x20, 2, 0xfb, 0x00, 0, 0x21, 3, // tmp = struct.new 0 (tmp, i)
			0x20, 1, 0x20, 2, 0x41, 0xff, 0x0f, 0x71, 0x20, 3, 0xfb, 0x0e, 1, // array.set 1 arr (i & 2047) tmp
			0x20, 3, 0x20, 3, 0xfb, 0x05, 0, 0, // struct.set 0 0 tmp tmp (triggers SATB barrier)
			0x20, 2, 0x41, 1, 0x6a, 0x21, 2, // i++
			0x0c, 1, // br loop
			0x0b,                                                    // end if
			0x0b,                                                    // end loop
			0x20, 1, 0x41, 0, 0xfb, 0x0b, 1, 0xd4, 0xfb, 0x02, 0, 1, // arr[0].1
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{4, 1, 0x63, 1, 1, 0x7f, 1, 0x63, 0, 1, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				cfg := NewRuntimeConfig().WithFeatures(gcFeats)
				c, err := Compile(cfg, mod)
				if err != nil {
					t.Fatalf("compile: %v", err)
				}
				defer c.Close()
				inst, err := Instantiate(c, InstantiateOptions{
					GC: GCConfig{
						Profile:      prof.profile,
						NurseryBytes: 32768,
					},
				})
				if err != nil {
					t.Fatalf("instantiate: %v", err)
				}
				defer inst.Close()
				// 120000 iterations * 16 B = ~1.9 MiB retained/churn -> triggers major GC + multiple SATB flushes
				res, err := inst.Invoke("run", 120000)
				if err != nil {
					t.Fatalf("invoke failed: %v", err)
				}
				// Last write to slot 0 is i = (119999 / 2048) * 2048 = 58 * 2048 = 118784
				if got := int32(res[0]); got != 118784 {
					t.Fatalf("got %d, want 118784", got)
				}
			})
		}
	})

	// 11. Fast BUMP: const-expr pretenuring + (start) checkpointing + pinned
	// mutation escape guard + large inline bump arrays.
	t.Run("BumpInitConstExprAndStartCheckpoint", func(t *testing.T) {
		// Types:
		//   0: (struct (field (mut i32)) (field (mut (ref null 0))))
		//   1: (array (mut i32))
		//   2: (func) -> ()                     [start]
		//   3: (func (param i32) (result i32))  [work: allocates garbage + 16 KiB array, reads globals]
		//   4: (func (param i32) (result i32))  [escape: mutates global1.field1 = struct.new 0 (arg, null)]
		//   5: (func (result i32))              [check: reads global1.field1.field0]
		typeSec := bhSec(1,
			6,
			0x5f, 2, 0x7f, 1, 0x63, 0, 1, // type 0: struct (mut i32, mut (ref null 0))
			0x5e, 0x7f, 1, // type 1: array (mut i32)
			0x60, 0, 0, // type 2: () -> ()
			0x60, 1, 0x7f, 1, 0x7f, // type 3: (i32) -> i32
			0x60, 1, 0x7f, 1, 0x7f, // type 4: (i32) -> i32
			0x60, 0, 1, 0x7f, // type 5: () -> i32
		)
		funcSec := bhSec(3, 4, 2, 3, 4, 5)
		// Global 0: immutable const-expr (ref 1) = array.new_fixed 1 0
		// Global 1: mutable (ref null 0) = ref.null 0 (initialized by start func 0)
		globalSec := bhSec(6,
			2,
			0x64, 1, 0, 0xfb, 0x08, 1, 0, 0x0b, // global 0: const (ref 1) array.new_fixed 1 0
			0x63, 0, 1, 0xd0, 0, 0x0b, // global 1: mut (ref null 0) ref.null 0
		)
		expSec := bhSec(7,
			3,
			4, 'w', 'o', 'r', 'k', 0x00, 1,
			6, 'e', 's', 'c', 'a', 'p', 'e', 0x00, 2,
			5, 'c', 'h', 'e', 'c', 'k', 0x00, 3,
		)
		startSec := bhSec(8, 0)

		// func 0 (start): global.set 1 (struct.new 0 (i32.const 42) (ref.null 0))
		startBody := []byte{
			0x41, 42, 0xd0, 0, 0xfb, 0x00, 0,
			0x24, 1,
		}
		// func 1 (work): allocate 4096-elem i32 array (16 KiB) + n structs, return arr[0] + global0.len + global1.0
		workBody := []byte{
			0x41, 7, 0x41, 0x80, 0x20, 0xfb, 0x06, 1, 0x21, 1, // arr = array.new 1 (7, 4096)
			0x03, 0x40, // loop
			0x20, 2, 0x20, 0, 0x48, // i < n
			0x04, 0x40,
			0x20, 2, 0xd0, 0, 0xfb, 0x00, 0, 0x1a, // drop (struct.new 0 (i, null))
			0x20, 2, 0x41, 1, 0x6a, 0x21, 2, // i++
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 1, 0x41, 0, 0xfb, 0x0b, 1, // arr[0] (= 7)
			0x23, 0, 0xfb, 0x0f, // array.len global0 (= 0)
			0x6a,
			0x23, 1, 0xd4, 0xfb, 0x02, 0, 0, // global1.0 (= 42)
			0x6a,
		}
		// func 2 (escape): global1.1 = struct.new 0 (arg, null); return arg
		escapeBody := []byte{
			0x23, 1, 0xd4,
			0x20, 0, 0xd0, 0, 0xfb, 0x00, 0,
			0xfb, 0x05, 0, 1, // struct.set 0 1
			0x20, 0,
		}
		// func 3 (check): return global1.1.0
		checkBody := []byte{
			0x23, 1, 0xd4,
			0xfb, 0x02, 0, 1, // field 1
			0xd4,
			0xfb, 0x02, 0, 0, // field 0
		}
		var codePayload []byte
		codePayload = append(codePayload, 4)
		codePayload = append(codePayload, bhFuncBody([]byte{0}, startBody)...)
		codePayload = append(codePayload, bhFuncBody([]byte{2, 1, 0x63, 1, 1, 0x7f}, workBody)...)
		codePayload = append(codePayload, bhFuncBody([]byte{0}, escapeBody)...)
		codePayload = append(codePayload, bhFuncBody([]byte{0}, checkBody)...)
		codeSec := bhSec(10, codePayload...)
		mod := bhMod(typeSec, funcSec, globalSec, expSec, startSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		inst, err := Instantiate(c, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileBump},
		})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		st := inst.gc.V6Store()
		// 1. Run 40 clean work iterations: CheckpointBumpInit should allow O(1)
		// rewinds with flat committed chunks and intact global1.
		for iter := 0; iter < 40; iter++ {
			res, err := inst.Invoke("work", 6000)
			if err != nil {
				t.Fatalf("work iter %d: %v", iter, err)
			}
			if got := int32(res[0]); got != 49 {
				t.Fatalf("work iter %d: got %d, want 49", iter, got)
			}
		}
		if st.Stats.EpochResetsFast < 39 {
			t.Fatalf("expected >= 39 fast bump resets after CheckpointBumpInit (iter 0 populates invoke cache), got %d", st.Stats.EpochResetsFast)
		}
		resetsBeforeSteady := st.Stats.EpochResetsFast
		chunksClean := st.Engine.Cage.CommittedChunks()
		for iter := 0; iter < 40; iter++ {
			res, err := inst.Invoke("work", 6000)
			if err != nil || int32(res[0]) != 49 {
				t.Fatalf("work steady iter %d: res=%v err=%v", iter, res, err)
			}
		}
		if got := st.Stats.EpochResetsFast - resetsBeforeSteady; got != 40 {
			t.Fatalf("expected 40 fast bump resets across 40 steady iterations, got %d", got)
		}
		if got := st.Engine.Cage.CommittedChunks(); got != chunksClean {
			t.Fatalf("expected flat committed chunks on steady clean bump loop: got %d, want %d", got, chunksClean)
		}

		// 2. Escape a fresh struct into global1.field1 (pinned by CheckpointBumpInit).
		if res, err := inst.Invoke("escape", 98765); err != nil || int32(res[0]) != 98765 {
			t.Fatalf("escape: res=%v err=%v", res, err)
		}
		// 3. Allocate heavy garbage across 40 more work calls; escaped node must
		// NOT be overwritten because pinned card became dirty (zero fast resets)!
		resetsAfterEscape := st.Stats.EpochResetsFast
		for iter := 0; iter < 40; iter++ {
			if res, err := inst.Invoke("work", 6000); err != nil || int32(res[0]) != 49 {
				t.Fatalf("post-escape work iter %d: res=%v err=%v", iter, res, err)
			}
		}
		if got := st.Stats.EpochResetsFast - resetsAfterEscape; got != 0 {
			t.Fatalf("expected 0 fast bump resets after mutating pinned start global, got %d", got)
		}
		res, err := inst.Invoke("check")
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if got := int32(res[0]); got != 98765 {
			t.Fatalf("escaped node in pinned start global was corrupted: got %d, want 98765", got)
		}
	})

	// 12. Typed-ref blocktype (0x64 0x11 where typeIdx 17 == opcode 0x11
	// call_indirect) must not miscount call sites in gcFrameFastCountConservativeSites
	// and must retain exact GC frame-root admission under tiny nurseries.
	t.Run("TypedRefBlockType17RootAdmission", func(t *testing.T) {
		// Define 18 types so type 17 is (struct (field i32)) and type 0..16 are dummy structs.
		var typePayload []byte
		typePayload = append(typePayload, 19) // 18 structs + 1 func
		for i := 0; i < 18; i++ {
			typePayload = append(typePayload, 0x5f, 1, 0x7f, 0) // struct (field i32)
		}
		typePayload = append(typePayload, 0x60, 1, 0x7f, 1, 0x7f) // type 18: (i32) -> i32
		typeSec := bhSec(1, typePayload...)
		funcSec := bhSec(3, 1, 18)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// Body: if (result (ref 17)) { struct.new 17 (arg) } else { struct.new 17 (99) }; struct.get 17 0
		body := []byte{
			0x20, 0,
			0x04, 0x64, 17, // if (result (ref 17)) -> 0x64 0x11!
			0x20, 0, 0xfb, 0x00, 17,
			0x05,
			0x41, 99, 0xfb, 0x00, 17,
			0x0b,
			0xfb, 0x02, 17, 0,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		cfg.gcProfile = GCProfileSluice
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		adm := c.GCNativeRootAdmission()
		if !adm.Exact {
			t.Fatalf("expected exact root admission for if (result (ref 17)), got %+v", adm)
		}
		inst, err := Instantiate(c, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileSluice, NurseryBytes: 32768},
		})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		res, err := inst.Invoke("run", 7)
		if err != nil || int32(res[0]) != 7 {
			t.Fatalf("run(7): res=%v err=%v", res, err)
		}
	})

	// 13. Dead-local GC ref below allocating pre-flush shortcut (r031 pattern):
	// `local.get $dead; ...; struct.new $box; call $use` under tiny nursery minor GC
	// must relocate the operand-stack copy rather than reloading the un-relocated dead local.
	t.Run("DeadLocalBelowAllocPreFlushRelocation", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (struct (field i32) (field i32))
		// type 2: (func (param (ref 0)) (param (ref 1)) (result i32))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 1, 0x7f, 0, // type 0
			0x5f, 2, 0x7f, 0, 0x7f, 0, // type 1
			0x60, 2, 0x64, 0, 0x64, 1, 1, 0x7f, // type 2
			0x60, 1, 0x7f, 1, 0x7f, // type 3
		)
		funcSec := bhSec(3, 2, 2, 3)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 1)
		// func 0 ($use): a.f0 + b.f0 + b.f1
		body0 := []byte{
			0x20, 0, 0xfb, 0x02, 0, 0,
			0x20, 1, 0xfb, 0x02, 1, 0,
			0x6a,
			0x20, 1, 0xfb, 0x02, 1, 1,
			0x6a,
		}
		// func 1 ($run): loop i=0..n-1: local 2 = struct.new 0 (i);
		// local.get 2 (dead after this get!); i; i+1; struct.new 1; call 0; sum += res
		// locals: 1:i32 (i), 2:(ref null 0) (tmp), 3:i32 (sum)
		body1 := []byte{
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48, // i < n
			0x04, 0x40,
			0x20, 1, 0xfb, 0x00, 0, 0x21, 2, // tmp = struct.new 0 (i)
			0x20, 2, 0xd4, // ref.as_non_null(tmp) — local 2 is DEAD after this!
			0x20, 1, 0x20, 1, 0x41, 1, 0x6a,
			0xfb, 0x00, 1, // struct.new 1 (may trigger minor GC!)
			0x10, 0, // call $use
			0x20, 3, 0x6a, 0x21, 3,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 3,
		}
		locals1 := []byte{3, 1, 0x7f, 1, 0x63, 0, 1, 0x7f}
		codeSec := bhSec(10, append(append([]byte{2}, bhFuncBody([]byte{0}, body0)...), bhFuncBody(locals1, body1)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		n := int32(2500)
		var want int32
		for i := int32(0); i < n; i++ {
			want += i + i + (i + 1)
		}
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			cfg := NewRuntimeConfig().WithFeatures(gcFeats)
			c, err := Compile(cfg, mod)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				c.Close()
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			res, err := inst.Invoke("run", uint64(uint32(n)))
			inst.Close()
			c.Close()
			if err != nil || int32(res[0]) != want {
				t.Fatalf("profile=%v run(%d): got %v err=%v, want %d", prof, n, res, err, want)
			}
		}
	})

	// 14. ref.i31 of negative i32 values in hot loops must zero-extend the 32-bit
	// tagged word ((uint32(v)<<1)|1) so ref.eq / i31.get_s / i31.get_u / ref.cast match.
	t.Run("RefI31NegativeValueEncoding", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x6d, 1, // type 0: (struct (field (mut eqref)))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (i32) -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// Loop i=0..n-1: a = ref.i31(-1 - i);
		// store a into struct, reload via struct.get, check ref.eq(reloaded, a) == 1
		// and i31.get_s(reloaded) == -1 - i.
		// locals: 1:i32 (i), 2:i32 (acc), 3:(ref null 0) (box), 4:eqref (v)
		body := []byte{
			0xd0, 0x6d, 0xfb, 0x00, 0, 0x21, 3, // box = struct.new 0 (null)
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x41, 0x7f, 0x20, 1, 0x6b, // -1 - i
			0xfb, 0x1c, // ref.i31
			0x22, 4, // local.tee 4
			0x20, 3, 0xd4, 0x20, 4, 0xfb, 0x05, 0, 0, // box.f0 = v
			0x20, 3, 0xd4, 0xfb, 0x02, 0, 0, // reload box.f0 (32-bit load!)
			0xd3, // ref.eq(v, reloaded) -> must be 1!
			0x20, 2, 0x6a, 0x21, 2,
			0x20, 4, 0xfb, 0x16, 0x6c, // ref.cast (ref i31)
			0xfb, 0x1d, // i31.get_s
			0x20, 2, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 2,
		}
		locals := []byte{4, 1, 0x7f, 1, 0x7f, 1, 0x63, 0, 1, 0x6d}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody(locals, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		n := int32(200)
		var want int32
		for i := int32(0); i < n; i++ {
			want += 1 + (-1 - i)
		}
		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		inst, err := Instantiate(c, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileSluice, VerifyAfterCollect: true},
		})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		res, err := inst.Invoke("run", uint64(uint32(n)))
		if err != nil || int32(res[0]) != want {
			t.Fatalf("run(%d): got %v err=%v, want %d", n, res, err, want)
		}
	})

	// 15. Multi-type rec group where a subtype's supertype is a sibling in the same
	// rec group (Supers[0].Rec == true) must resolve supertype depth accurately in
	// ref.test / ref.cast / br_on_cast.
	t.Run("RecGroupLocalSupertypeCastAndTest", func(t *testing.T) {
		// type 0: unrelated dummy struct (shifts rec group base to 1!)
		// rec group (types 1, 2, 3):
		//   type 1: (sub (struct (field i32)))
		//   type 2: (sub 1 (struct (field i32) (field i32)))
		//   type 3: (sub final 2 (struct (field i32) (field i32) (field i32)))
		// type 4: (func (param i32) (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 1, 0x7f, 0, // type 0
			0x4e, 3, // rec group of 3 types (indices 1, 2, 3)
			0x50, 0, 0x5f, 1, 0x7f, 0, // type 1: non-final root
			0x50, 1, 1, 0x5f, 2, 0x7f, 0, 0x7f, 0, // type 2: sub 1 (non-final, depth 1)
			0x4f, 1, 2, 0x5f, 3, 0x7f, 0, 0x7f, 0, 0x7f, 0, // type 3: sub final 2 (depth 2)
			0x60, 1, 0x7f, 1, 0x7f, // type 4
		)
		funcSec := bhSec(3, 1, 4)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// Construct type 3 (depth 2), test against type 1 (root), type 2 (mid), type 3 (leaf), type 0 (unrelated),
		// and cast to non-final type 2 and read field 1.
		// locals: 1:anyref
		body := []byte{
			0x20, 0, 0x41, 10, 0x41, 20, 0xfb, 0x00, 3, 0x21, 1, // local 1 = new type3(arg, 10, 20)
			0x20, 1, 0xfb, 0x14, 1, // ref.test (ref 1) -> 1
			0x20, 1, 0xfb, 0x14, 2, // ref.test (ref 2) -> 1
			0x6a,
			0x20, 1, 0xfb, 0x14, 3, // ref.test (ref 3) -> 1
			0x6a,
			0x20, 1, 0xfb, 0x14, 0, // ref.test (ref 0) -> 0
			0x6a,
			0x20, 1, 0xfb, 0x16, 2, // ref.cast (ref 2) -> succeeds!
			0xfb, 0x02, 2, 1, // struct.get 2 1 -> 10
			0x6a,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{1, 1, 0x6e}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		inst, err := Instantiate(c, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileSluice, VerifyAfterCollect: true},
		})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		res, err := inst.Invoke("run", 5)
		if err != nil || int32(res[0]) != 13 {
			t.Fatalf("run(5): got %v err=%v, want 13", res, err)
		}
	})

	// 16. Table of concrete array references uses 8-byte compact entries (not 32-byte
	// funcref descriptors) and retains live elements across table.grow and minor GC.
	t.Run("TableOfConcreteArrayRefs", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (i32) -> i32
		)
		funcSec := bhSec(3, 1, 1)
		// table 0: (table 4 (ref null 0))
		tableSec := bhSec(4, 1, 0x63, 0, 0x00, 4)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// Fill table slots 0..3 with distinct arrays, grow table by 4 with a new array,
		// allocate garbage to trigger minor GC, and sum elements read back via table.get.
		// locals: 1:i32 (i), 2:i32 (sum)
		body := []byte{
			0x03, 0x40,
			0x20, 1, 0x41, 4, 0x48,
			0x04, 0x40,
			0x20, 1,
			0x20, 0, 0x20, 1, 0x6a, 0x41, 4, 0xfb, 0x06, 0, // array.new 0 (arg+i, 4)
			0x26, 0, // table.set 0
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			// table.grow 0 (init=array.new 0 (arg+10, 4), delta=4)
			0x20, 0, 0x41, 10, 0x6a, 0x41, 4, 0xfb, 0x06, 0,
			0x41, 4,
			0xfc, 15, 0, // table.grow 0
			0x1a, // drop old size
			// Read back slots 0..7 and sum arr[0]
			0x41, 0, 0x21, 1,
			0x03, 0x40,
			0x20, 1, 0x41, 8, 0x48,
			0x04, 0x40,
			0x20, 1, 0x25, 0, // table.get 0
			0x41, 0, 0xfb, 0x0b, 0, // array.get 0
			0x20, 2, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 2,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{1, 2, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, tableSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			// arg=5: slots 0..3 have 5,6,7,8 (=26), slots 4..7 have 15*4 (=60) => 86
			res, err := inst.Invoke("run", 5)
			inst.Close()
			if err != nil || int32(res[0]) != 86 {
				t.Fatalf("profile=%v run(5): got %v err=%v, want 86", prof, res, err)
			}
		}
	})

	// 17. Loop with struct.new + global.set (publish) + trap (i32.div_s by 0) must
	// not leave MutatorCtx.AllocPtr stale behind the published object after unwinding.
	t.Run("LoopAllocHoistTrapAfterPublish", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5f, 2, 0x7f, 0, 0x7f, 0, // type 0: (struct (field i32) (field i32))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (i32) -> i32
		)
		funcSec := bhSec(3, 2, 1, 1)
		// global 0: (mut (ref null 0)) = ref.null 0
		globSec := bhSec(6, 1, 0x63, 0, 1, 0xd0, 0, 0x0b)
		expSec := bhSec(7, 2,
			7, 'p', 'u', 'b', 't', 'r', 'a', 'p', 0x00, 0,
			5, 'c', 'h', 'e', 'c', 'k', 0x00, 1,
		)
		// func 0 ($pubtrap): loop i=0..arg-1:
		//   g0 = struct.new 0 (0x123456, 0x654321)
		//   if i == 2 { _ = 1 / 0 } // trap after publishing!
		// locals: 1:i32 (i)
		body0 := []byte{
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x41, 0xd6, 0xe8, 0xc8, 0x00, // 0x123456 (1193046)
			0x41, 0xa1, 0x86, 0x95, 0x03, // 0x654321 (6636321)
			0xfb, 0x00, 0,
			0x24, 0, // global.set 0 (publish!)
			0x20, 1, 0x41, 2, 0x46,
			0x04, 0x40,
			0x41, 1, 0x41, 0, 0x6d, 0x1a, // i32.div_s by 0 -> trap!
			0x0b,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x41, 0,
		}
		// func 1 ($check): allocate 500 structs (overwriting anything ahead of AllocPtr)
		// then return g0.f0 + g0.f1.
		body1 := []byte{
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x41, 99, 0x41, 77, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x23, 0, 0xfb, 0x02, 0, 0,
			0x23, 0, 0xfb, 0x02, 0, 1,
			0x6a,
		}
		codeSec := bhSec(10, append(append([]byte{2}, bhFuncBody([]byte{1, 1, 0x7f}, body0)...), bhFuncBody([]byte{1, 1, 0x7f}, body1)...)...)
		mod := bhMod(typeSec, funcSec, globSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			if _, err := inst.Invoke("pubtrap", 5); err == nil {
				inst.Close()
				t.Fatalf("profile=%v expected trap from pubtrap(5)", prof)
			}
			res, err := inst.Invoke("check", 500)
			inst.Close()
			want := int32(0x123456 + 0x654321)
			if err != nil || int32(res[0]) != want {
				t.Fatalf("profile=%v check(500): got %v err=%v, want %d (published object overwritten after trap!)", prof, res, err, want)
			}
		}
	})

	// 18. Compile with default config, then instantiate with Sluice/Dredge on a
	// vtable call_ref module (r009 pattern) must propagate gcV6ABI into the frozen
	// execution snapshot so FuncRefEntryInternal matches RailIR call_ref ABI.
	t.Run("CompileSnapshotPropagatesCageABIForCallRef", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (func (param anyref) (result i32))
		// type 2: (struct (field (ref 1)) (field (ref 0)))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 1, 0x7f, 0, // type 0
			0x60, 1, 0x6e, 1, 0x7f, // type 1
			0x5f, 2, 0x64, 1, 0, 0x64, 0, 0, // type 2
			0x60, 1, 0x7f, 1, 0x7f, // type 3
		)
		funcSec := bhSec(3, 2, 1, 3)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 1)
		// elem 0: declare func 0
		elemSec := bhSec(9, 1, 0x03, 0x00, 1, 0)
		// func 0: (param anyref) -> (ref.cast (ref 2) -> field 1 -> field 0)
		body0 := []byte{
			0x20, 0, 0xfb, 0x16, 2, 0xfb, 0x02, 2, 1, 0xfb, 0x02, 0, 0,
		}
		// func 1: loop i=0..n-1: box = struct.new 2 (ref.func 0, struct.new 0 (i)); sum += call_ref 1(box, box.f0)
		body1 := []byte{
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0xd2, 0, 0x20, 1, 0xfb, 0x00, 0, 0xfb, 0x00, 2, 0x22, 3,
			0x20, 3, 0xd4, 0xfb, 0x02, 2, 0,
			0x14, 1, // call_ref 1
			0x20, 2, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 2,
		}
		locals1 := []byte{3, 1, 0x7f, 1, 0x7f, 1, 0x63, 2}
		codeSec := bhSec(10, append(append([]byte{2}, bhFuncBody([]byte{0}, body0)...), bhFuncBody(locals1, body1)...)...)
		mod := bhMod(typeSec, funcSec, expSec, elemSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		inst, err := Instantiate(c, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileSluice, NurseryBytes: 32768, VerifyAfterCollect: true},
		})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		res, err := inst.Invoke("run", 100)
		if err != nil || int32(res[0]) != 4950 {
			t.Fatalf("run(100): got %v err=%v, want 4950", res, err)
		}
	})

	// 19. Large struct with 8-byte i64 field at offset 65532 (straddling the 64 KiB
	// guard page boundary) must emit an explicit null check and return a clean Wasm
	// null-reference trap rather than crashing with SIGSEGV.
	t.Run("GuardPage64KiBStraddleNullCheck", func(t *testing.T) {
		// 16382 i32 fields: header (4B) + 16382*4 (65528B) = 65532 -> wait: i64 requires
		// 8-byte alignment, so offset 65532 aligns to 65536! Use 16381 i32 fields + 2 i16
		// or 16382 i32 fields with a 4B i32 at 65532 (fits) AND a 4B i32 at 65536 (past 64KiB)!
		// Even better: 16381 i32 fields (4 + 65524 = 65528), then i32 (65528..65532),
		// then i32 (65532..65536), then i64 (65536..65544): off=65536 >= 65536.
		// And for straddling: 16381 i32 fields + 3 i8 fields (off 65528..65531) + 1 i16? (align 2 -> 65532)
		// + wait: aligned 8B field can't start at 65532, only 4B/8B aligned!
		// Test field at offset 65536 (past guard page) on null struct ref -> clean trap!
		var fields []byte
		nFields := uint32(16384)
		// append U32 LEB(nFields)
		v := nFields
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				b |= 0x80
			}
			fields = append(fields, b)
			if v == 0 {
				break
			}
		}
		for i := uint32(0); i < nFields; i++ {
			fields = append(fields, 0x7f, 0) // (field i32)
		}
		typePayload := []byte{2, 0x5f}
		typePayload = append(typePayload, fields...)
		typePayload = append(typePayload, 0x60, 0, 1, 0x7f) // type 1: () -> i32
		typeSec := bhSec(1, typePayload...)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// ref.null 0; struct.get 0 16383 (offset = 4 + 16383*4 = 65536!)
		body := []byte{0xd0, 0, 0xfb, 0x02, 0, 0xff, 0xff, 0x00}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile (default): %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump, GCProfileThroughput} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			_, err = inst.Invoke("run")
			inst.Close()
			if err == nil {
				t.Fatalf("profile=%v expected null-reference trap for distant struct field offset 65536", prof)
			}
		}
		// Also test direct cage-ABI compilation with BoundsChecksSoftware.
		swCfg := NewRuntimeConfig().WithFeatures(gcFeats).WithBoundsChecks(BoundsChecksExplicit)
		swCfg.gcProfile = GCProfileSluice
		cSW, err := Compile(swCfg, mod)
		if err != nil {
			t.Fatalf("compile (software bounds): %v", err)
		}
		defer cSW.Close()
		instSW, err := Instantiate(cSW, InstantiateOptions{
			GC: GCConfig{Profile: GCProfileSluice, VerifyAfterCollect: true},
		})
		if err != nil {
			t.Fatalf("instantiate (software bounds): %v", err)
		}
		_, err = instSW.Invoke("run")
		instSW.Close()
		if err == nil {
			t.Fatalf("software bounds: expected null-reference trap for distant struct field offset 65536")
		}
	})

	// 20. Shared optimizer: CSE on immutable struct.get of non-null ref (must use
	// nullable scratch local so local initialization validates) and recursive leaf
	// inlining with explicit return / local.tee must preserve exact semantics.
	t.Run("SharedOptNonNullCSEAndRecursiveLeafReturn", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (struct (field (ref 0)))  -- immutable non-null ref field!
		// type 2: (func (param (ref 1)) (result i32))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 1, 0x7f, 0, // type 0
			0x5f, 1, 0x64, 0, 0, // type 1: (struct (field (ref 0)))
			0x60, 1, 0x64, 1, 1, 0x7f, // type 2
			0x60, 1, 0x7f, 1, 0x7f, // type 3
		)
		funcSec := bhSec(3, 3, 2, 3, 3)
		expSec := bhSec(7, 2,
			3, 'c', 's', 'e', 0x00, 1,
			3, 'r', 'e', 'c', 0x00, 2,
		)
		// func 0 ($use): read param0.f0 three times (triggers immutable struct.get CSE on non-null ref!)
		body0 := []byte{
			0x20, 0, 0xfb, 0x02, 1, 0, 0xfb, 0x02, 0, 0,
			0x20, 0, 0xfb, 0x02, 1, 0, 0xfb, 0x02, 0, 0,
			0x6a,
			0x20, 0, 0xfb, 0x02, 1, 0, 0xfb, 0x02, 0, 0,
			0x6a,
		}
		// func 1 ($cse): struct.new 1 (struct.new 0 (arg)); call $use
		body1 := []byte{
			0x20, 0, 0xfb, 0x00, 0, 0xfb, 0x00, 1, 0x10, 0,
		}
		// func 2 ($rec): recursive function with early `return` in base case AND local.tee
		// if (n <= 1) { return (n + 5) }
		// return rec(n - 1) + rec(n - 2)
		// With 6 extra i32 locals to exercise the recursive-leaf inliner.
		body2 := []byte{
			0x20, 0, 0x41, 1, 0x4c, // n <= 1
			0x04, 0x40,
			0x20, 0, 0x41, 5, 0x6a, 0x0f, // return n + 5
			0x0b,
			0x20, 0, 0x41, 1, 0x6b, 0x10, 2, // rec(n-1)
			0x20, 0, 0x41, 2, 0x6b, 0x10, 2, // rec(n-2)
			0x6a,
		}
		codeSec := bhSec(10, append(append(append([]byte{3},
			bhFuncBody([]byte{0}, body0)...),
			bhFuncBody([]byte{0}, body1)...),
			bhFuncBody([]byte{1, 6, 0x7f}, body2)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		var wantRec func(int32) int32
		wantRec = func(n int32) int32 {
			if n <= 1 {
				return n + 5
			}
			return wantRec(n-1) + wantRec(n-2)
		}
		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			res1, err := inst.Invoke("cse", 11)
			if err != nil || int32(res1[0]) != 33 {
				inst.Close()
				t.Fatalf("profile=%v cse(11): got %v err=%v, want 33", prof, res1, err)
			}
			for _, n := range []int32{0, 1, 2, 3, 4, 5, 7, 10} {
				res2, err := inst.Invoke("rec", uint64(uint32(n)))
				if err != nil || int32(res2[0]) != wantRec(n) {
					inst.Close()
					t.Fatalf("profile=%v rec(%d): got %v err=%v, want %d", prof, n, res2, err, wantRec(n))
				}
			}
			inst.Close()
		}
	})

	// 21. Array loop with a cold allocating helper call + traced-ref array.set must
	// not keep stale hoisted array base pointers across GC relocations.
	t.Run("ArrayLoopHoistWithColdCallAndTracedSet", func(t *testing.T) {
		// type 0: (struct (field i32))
		// type 1: (array (mut (ref null 0)))
		// type 2: (func (param i32) (result (ref 0)))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 1, 0x7f, 0, // type 0
			0x5e, 0x63, 0, 1, // type 1: array (mut (ref null 0))
			0x60, 1, 0x7f, 1, 0x64, 0, // type 2
			0x60, 1, 0x7f, 1, 0x7f, // type 3
		)
		funcSec := bhSec(3, 2, 2, 3)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 1)
		// func 0 ($mk): allocate 32 garbage structs then return struct.new 0 (arg)
		body0 := []byte{
			0x03, 0x40,
			0x20, 1, 0x41, 32, 0x48,
			0x04, 0x40,
			0x20, 1, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 0, 0xfb, 0x00, 0,
		}
		// func 1 ($run): arr = array.new 1 (null, 16);
		// loop i=0..n-1:
		//   if (i & 31) == 0 { arr[i & 15] = call $mk(i) } else { arr[i & 15] = struct.new 0 (i) }
		//   sum += arr[i & 15].f0
		// locals: 1:i32 (i), 2:i32 (sum), 3:(ref null 1) (arr)
		body1 := []byte{
			0xd0, 0, 0x41, 16, 0xfb, 0x06, 1, 0x21, 3,
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x20, 3, 0x20, 1, 0x41, 15, 0x71, // arr, i&15
			0x20, 1, 0x41, 31, 0x71, 0x45, // (i&31)==0
			0x04, 0x64, 0,
			0x20, 1, 0x10, 0, // call $mk(i) — forces minor+major GC!
			0x05,
			0x20, 1, 0xfb, 0x00, 0,
			0x0b,
			0xfb, 0x0e, 1, // array.set 1
			0x20, 3, 0x20, 1, 0x41, 15, 0x71, 0xfb, 0x0b, 1, 0xd4, 0xfb, 0x02, 0, 0,
			0x20, 2, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 2,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{1, 1, 0x7f}, body0)...),
			bhFuncBody([]byte{2, 2, 0x7f, 1, 0x63, 1}, body1)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		n := int32(400)
		want := n * (n - 1) / 2
		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			res, err := inst.Invoke("run", uint64(uint32(n)))
			inst.Close()
			if err != nil || int32(res[0]) != want {
				t.Fatalf("profile=%v run(%d): got %v err=%v, want %d", prof, n, res, err, want)
			}
		}
	})

	// 22. Re-entrant Go host callback that re-enters the same Wasm instance and
	// allocates enough GC objects to trigger minor+major collections must keep
	// the outer Wasm caller's live GC references intact and relocated on return.
	t.Run("ReentrantHostCallbackGCRefRelocation", func(t *testing.T) {
		// type 0: (struct (field i32) (field i32))
		// type 1: (func (param i32) (result i32))  -- import "env" "cb"
		// type 2: (func (param i32) (result i32))  -- export "churn"
		// type 3: (func (param i32) (result i32))  -- export "outer"
		typeSec := bhSec(1, 4,
			0x5f, 2, 0x7f, 0, 0x7f, 0,
			0x60, 1, 0x7f, 1, 0x7f,
			0x60, 1, 0x7f, 1, 0x7f,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		impSec := bhSec(2, 1, 3, 'e', 'n', 'v', 2, 'c', 'b', 0x00, 1)
		funcSec := bhSec(3, 2, 2, 3)
		expSec := bhSec(7, 2,
			5, 'c', 'h', 'u', 'r', 'n', 0x00, 1,
			5, 'o', 'u', 't', 'e', 'r', 0x00, 2,
		)
		// func 1 ($churn): allocate n structs in a loop to force minor+major GC
		bodyChurn := []byte{
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x20, 1, 0x20, 1, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 0,
		}
		// func 2 ($outer): allocate s1=(arg, arg+1), s2=(arg+2, arg+3), call import cb(arg),
		// then verify s1.0 + s1.1 + s2.0 + s2.1 + cbResult.
		bodyOuter := []byte{
			0x20, 0, 0x20, 0, 0x41, 1, 0x6a, 0xfb, 0x00, 0, 0x21, 1, // s1
			0x20, 0, 0x41, 2, 0x6a, 0x20, 0, 0x41, 3, 0x6a, 0xfb, 0x00, 0, 0x21, 2, // s2
			0x20, 0, 0x10, 0, 0x21, 3, // res = call import cb(arg)
			0x20, 1, 0xd4, 0xfb, 0x02, 0, 0,
			0x20, 1, 0xd4, 0xfb, 0x02, 0, 1, 0x6a,
			0x20, 2, 0xd4, 0xfb, 0x02, 0, 0, 0x6a,
			0x20, 2, 0xd4, 0xfb, 0x02, 0, 1, 0x6a,
			0x20, 3, 0x6a,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{1, 1, 0x7f}, bodyChurn)...),
			bhFuncBody([]byte{2, 2, 0x63, 0, 1, 0x7f}, bodyOuter)...)...)
		mod := bhMod(typeSec, impSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			var inst *Instance
			var cbErr error
			imports := NewImports()
			imports.HostFunc("env", "cb", CallerHostCallFunc(func(caller Caller, hc HostCall) {
				arg := hc.I32(0)
				r, err := inst.InvokeFromHost(context.Background(), caller, "churn", 3000)
				if err != nil {
					cbErr = err
					hc.SetI32(0, -1)
					return
				}
				hc.SetI32(0, int32(r[0])+arg)
			}))
			var err error
			inst, err = Instantiate(c, InstantiateOptions{
				Imports: imports,
				GC:      GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			for iter := int32(1); iter <= 5; iter++ {
				res, err := inst.Invoke("outer", uint64(uint32(iter*10)))
				if err != nil || cbErr != nil {
					inst.Close()
					t.Fatalf("profile=%v iter=%d: err=%v cbErr=%v", prof, iter, err, cbErr)
				}
				x := iter * 10
				want := x + (x + 1) + (x + 2) + (x + 3) + (3000 + x)
				if int32(res[0]) != want {
					inst.Close()
					t.Fatalf("profile=%v iter=%d: got %d, want %d", prof, iter, int32(res[0]), want)
				}
			}
			inst.Close()
		}
	})

	// 23. Host ExternRef -> any.convert_extern -> cage struct anyref field -> Minor+Major GC ->
	// extern.convert_any -> ExternRefValue round-trip, AND Wasm struct -> extern.convert_any ->
	// externref local/global/struct field -> Minor+Major GC -> any.convert_extern -> ref.cast
	// must never truncate, SIGBUS, or lose relocated objects.
	t.Run("ExternConvertAnyAndHostExternValAcrossGC", func(t *testing.T) {
		// type 0: (struct (field (mut i32)) (field (mut anyref)) (field (mut externref)))
		// type 1: (func (param i32) (param externref) (result (ref 0)))
		// type 2: (func (param (ref 0)) (result i32 externref))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 3, 0x7f, 1, 0x6e, 1, 0x6f, 1,
			0x60, 2, 0x7f, 0x6f, 1, 0x64, 0,
			0x60, 1, 0x64, 0, 2, 0x7f, 0x6f,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		funcSec := bhSec(3, 3, 1, 2, 3)
		// global 0: (mut externref) = ref.null extern
		globSec := bhSec(6, 1, 0x6f, 1, 0xd0, 0x6f, 0x0b)
		expSec := bhSec(7, 3,
			4, 'm', 'a', 'k', 'e', 0x00, 0,
			4, 'r', 'e', 'a', 'd', 0x00, 1,
			5, 'c', 'h', 'u', 'r', 'n', 0x00, 2,
		)
		// func 0 ($make(v, hostExt)):
		//   inner = struct.new 0 (v + 100, any.convert_extern(hostExt), ref.null extern)
		//   extOfInner = extern.convert_any(inner)
		//   global.set 0 extOfInner
		//   return struct.new 0 (v, any.convert_extern(hostExt), extOfInner)
		bodyMake := []byte{
			0x20, 0, 0x41, 0xe4, 0x00, 0x6a, // v + 100
			0x20, 1, 0xfb, 0x1a, // any.convert_extern(hostExt)
			0xd0, 0x6f,
			0xfb, 0x00, 0, // inner
			0xfb, 0x1b, // extern.convert_any(inner)
			0x22, 2, // local 2 = extOfInner
			0x24, 0, // global.set 0 extOfInner
			0x20, 0,
			0x20, 1, 0xfb, 0x1a, // any.convert_extern(hostExt)
			0x20, 2,
			0xfb, 0x00, 0,
		}
		// func 1 ($read(s)):
		//   inner1 = ref.cast (ref 0) (any.convert_extern(s.f2))
		//   inner2 = ref.cast (ref 0) (any.convert_extern(global.get 0))
		//   return (s.f0 + inner1.f0 + ref.test any(s.f1) + ref.test eq(s.f1) + (ref.eq(inner1, inner2)?10:0), extern.convert_any(s.f1))
		bodyRead := []byte{
			0x20, 0, 0xfb, 0x02, 0, 2, 0xfb, 0x1a, 0xfb, 0x16, 0, 0x21, 1, // inner1
			0x23, 0, 0xfb, 0x1a, 0xfb, 0x16, 0, 0x21, 2, // inner2
			0x20, 0, 0xfb, 0x02, 0, 0, // s.f0
			0x20, 1, 0xd4, 0xfb, 0x02, 0, 0, 0x6a, // + inner1.f0
			0x20, 0, 0xfb, 0x02, 0, 1, 0xfb, 0x14, 0x6e, 0x6a, // + ref.test (ref any) -> 1
			0x20, 0, 0xfb, 0x02, 0, 1, 0xfb, 0x14, 0x6d, 0x6a, // + ref.test (ref eq) -> 0
			0x20, 1, 0x20, 2, 0xd3, 0x6a, // + ref.eq(inner1, inner2) -> 1 (when latest)
			0x20, 0, 0xfb, 0x02, 0, 1, 0xfb, 0x1b, // extern.convert_any(s.f1)
		}
		// func 2 ($churn(n)): allocate n structs in loop
		bodyChurn := []byte{
			0x03, 0x40, 0x20, 1, 0x20, 0, 0x48, 0x04, 0x40,
			0x20, 1, 0xd0, 0x6e, 0xd0, 0x6f, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 1, 0x0b, 0x0b,
			0x20, 0,
		}
		codeSec := bhSec(10, append(append(append([]byte{3},
			bhFuncBody([]byte{1, 1, 0x6f}, bodyMake)...),
			bhFuncBody([]byte{1, 2, 0x63, 0}, bodyRead)...),
			bhFuncBody([]byte{1, 1, 0x7f}, bodyChurn)...)...)
		mod := bhMod(typeSec, funcSec, globSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			extRef, err := inst.NewExternRef("host-payload-v6")
			if err != nil {
				inst.Close()
				t.Fatalf("profile=%v NewExternRef: %v", prof, err)
			}
			r1, err := inst.InvokeValues(context.Background(), "make", ValueI32(17), ValueExternRef(extRef))
			if err != nil {
				inst.Close()
				t.Fatalf("profile=%v make: %v", prof, err)
			}
			heldRef := r1[0].GCRef()
			if _, err := inst.Invoke("churn", 2500); err != nil {
				inst.Close()
				t.Fatalf("profile=%v churn: %v", prof, err)
			}
			r2, err := inst.InvokeValues(context.Background(), "read", ValueGCRef(heldRef))
			if err != nil {
				inst.Close()
				t.Fatalf("profile=%v read: %v", prof, err)
			}
			// want = 17 + (17+100) + 1(any) + 0(eq) + 1(ref.eq) = 136
			if got := r2[0].I32(); got != 136 {
				inst.Close()
				t.Fatalf("profile=%v read val: got %d, want 136", prof, got)
			}
			gotHost, ok := inst.ExternRefValue(r2[1].ExternRef())
			inst.Close()
			if !ok || gotHost != "host-payload-v6" {
				t.Fatalf("profile=%v ExternRefValue: got (%v, %v), want (%q, true)", prof, gotHost, ok, "host-payload-v6")
			}
		}
	})

	// 24. Loop BCE with non-unit step and signed comparison must still trap on
	// negative initial indices and signed step-addition wraparound, and leave
	// the instance healthy after repeated traps on cached invoke paths.
	t.Run("BCENegativeStartAndStepOverflowTraps", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 1: (len, start, step) -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// arr = array.new 0 (7, len); i = start; loop: if i <s len { acc += arr[i]; i += step; br loop }
		body := []byte{
			0x41, 7, 0x20, 0, 0xfb, 0x06, 0, 0x21, 3,
			0x20, 1, 0x21, 4,
			0x03, 0x40,
			0x20, 4, 0x20, 0, 0x48, // i <s len
			0x04, 0x40,
			0x20, 3, 0x20, 4, 0xfb, 0x0b, 0,
			0x20, 5, 0x6a, 0x21, 5,
			0x20, 4, 0x20, 2, 0x6a, 0x21, 4,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 5,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{2, 1, 0x63, 0, 2, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			// Valid step=3 across 0..20 -> indices 0,3,6,9,12,15,18 -> 7*7 = 49
			res, err := inst.Invoke("run", 20, 0, 3)
			if err != nil || int32(res[0]) != 49 {
				inst.Close()
				t.Fatalf("profile=%v valid run: got %v err=%v want 49", prof, res, err)
			}
			// Negative start (-1) with i <s len must trap OOB!
			if _, err := inst.Invoke("run", 20, uint64(uint32(0xffffffff)), 1); err == nil {
				inst.Close()
				t.Fatalf("profile=%v negative start: expected OOB trap", prof)
			}
			// Signed wraparound (10 + 0x7ffffff6 = -2147483648 < 20) must trap OOB!
			if _, err := inst.Invoke("run", 20, 10, uint64(uint32(0x7ffffff6))); err == nil {
				inst.Close()
				t.Fatalf("profile=%v step overflow: expected OOB trap", prof)
			}
			// Instance must remain healthy after traps!
			res, err = inst.Invoke("run", 20, 0, 3)
			inst.Close()
			if err != nil || int32(res[0]) != 49 {
				t.Fatalf("profile=%v post-trap run: got %v err=%v want 49", prof, res, err)
			}
		}
	})

	// 25. Runtime.Instantiate must resolve compiled GC profile mismatches cleanly,
	// prepared WasmFunc.Call must hold EnterNative/LeaveNative under Dredge, and
	// multi-value GC reference returns must survive concurrent Dredge GC without
	// an unrooted window between LeaveNative and translatePublicReferenceResults.
	t.Run("RuntimeInstantiatePreparedCallAndMultiRefReturn", func(t *testing.T) {
		typeSec := bhSec(1, 3,
			0x5f, 1, 0x7f, 0, // type 0: (struct (field i32))
			0x60, 1, 0x7f, 2, 0x64, 0, 0x64, 0, // type 1: (i32) -> ((ref 0), (ref 0))
			0x60, 2, 0x64, 0, 0x64, 0, 1, 0x7f, // type 2: ((ref 0), (ref 0)) -> i32
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 2,
			4, 'm', 'a', 'k', 'e', 0x00, 0,
			3, 's', 'u', 'm', 0x00, 1,
		)
		// func 0 ($make(n)): churn n structs then return (struct.new 0 (n), struct.new 0 (n+7))
		bodyMake := []byte{
			0x03, 0x40, 0x20, 1, 0x20, 0, 0x48, 0x04, 0x40,
			0x20, 1, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 1, 0x0b, 0x0b,
			0x20, 0, 0xfb, 0x00, 0,
			0x20, 0, 0x41, 7, 0x6a, 0xfb, 0x00, 0,
		}
		// func 1 ($sum(a, b)): a.f0 + b.f0
		bodySum := []byte{
			0x20, 0, 0xfb, 0x02, 0, 0,
			0x20, 1, 0xfb, 0x02, 0, 0,
			0x6a,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{1, 1, 0x7f}, bodyMake)...),
			bhFuncBody([]byte{0}, bodySum)...)...)
		modBytes := bhMod(typeSec, funcSec, expSec, codeSec)

		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithFeatures(gcFeats)))
			mod, err := rt.Compile(modBytes)
			if err != nil {
				rt.Close()
				t.Fatalf("rt.Compile profile=%v: %v", prof, err)
			}
			inst, err := rt.Instantiate(context.Background(), mod, WithGC(GCConfig{
				Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true,
			}))
			if err != nil {
				mod.Close()
				rt.Close()
				t.Fatalf("rt.Instantiate profile=%v: %v", prof, err)
			}
			fnMake, err := inst.WasmFunc("make")
			if err != nil {
				inst.Close()
				mod.Close()
				rt.Close()
				t.Fatalf("profile=%v WasmFunc(make): %v", prof, err)
			}
			fnSum, err := inst.WasmFunc("sum")
			if err != nil {
				inst.Close()
				mod.Close()
				rt.Close()
				t.Fatalf("profile=%v WasmFunc(sum): %v", prof, err)
			}
			for iter := int32(1); iter <= 8; iter++ {
				n := iter * 300
				res, err := fnMake.Invoke(uint64(uint32(n)))
				if err != nil {
					inst.Close()
					mod.Close()
					rt.Close()
					t.Fatalf("profile=%v iter=%d make: %v", prof, iter, err)
				}
				sumRes, err := fnSum.Invoke(res[0], res[1])
				if err != nil {
					inst.Close()
					mod.Close()
					rt.Close()
					t.Fatalf("profile=%v iter=%d sum: %v", prof, iter, err)
				}
				if got := int32(sumRes[0]); got != 2*n+7 {
					inst.Close()
					mod.Close()
					rt.Close()
					t.Fatalf("profile=%v iter=%d: got %d, want %d", prof, iter, got, 2*n+7)
				}
			}
			inst.Close()
			mod.Close()
			rt.Close()
		}
	})

	// 26. Struct-only module using extern.convert_any / any.convert_extern with a
	// numeric () -> i32 export must retain exact compiled gcFrameRoots under v6
	// so live structs on the native stack survive minor+major GC.
	t.Run("StructOnlyExternConvertExactFrameRoots", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x7f, 0, // type 0: (struct (field i32))
			0x60, 0, 1, 0x7f, // type 1: () -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// local 0: (ref null 0), local 1: externref, local 2: i32
		body := []byte{
			0x41, 42, 0xfb, 0x00, 0, 0x22, 0, // local 0 = struct.new 0 (42)
			0xfb, 0x1b, 0x21, 1, // local 1 = extern.convert_any(local 0)
			// churn 3000 structs to force minor + major GC
			0x03, 0x40, 0x20, 2, 0x41, 0xb8, 0x17, 0x48, 0x04, 0x40,
			0x20, 2, 0xfb, 0x00, 0, 0x1a,
			0x20, 2, 0x41, 1, 0x6a, 0x21, 2, 0x0c, 1, 0x0b, 0x0b,
			// read both local 0 and any.convert_extern(local 1)
			0x20, 0, 0xd4, 0xfb, 0x02, 0, 0,
			0x20, 1, 0xfb, 0x1a, 0xfb, 0x16, 0, 0xfb, 0x02, 0, 0,
			0x6a,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{3, 1, 0x63, 0, 1, 0x6f, 1, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		cfg.gcProfile = GCProfileSluice
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		if adm := c.GCNativeRootAdmission(); !adm.Exact {
			t.Fatalf("struct-only extern-convert module lost exact frame roots: %+v", adm)
		}
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			res, err := inst.Invoke("run")
			inst.Close()
			if err != nil || int32(res[0]) != 84 {
				t.Fatalf("profile=%v run: got %v err=%v want 84", prof, res, err)
			}
		}
	})

	// 27. Shared optimizer: scalar-replaced struct.new_default with abstract
	// nullable ref field (anyref), loop with stack-polymorphic extra value before
	// `br 0`, and recursive leaf with extra value before `return` must preserve
	// exact Wasm semantics without misencoding `ref.null any` or leaking values.
	t.Run("SharedOptAbstractNullAndStackPolymorphic", func(t *testing.T) {
		typeSec := bhSec(1, 3,
			0x5f, 2, 0x7f, 1, 0x6e, 1, // type 0: (struct (field (mut i32)) (field (mut anyref)))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (i32) -> i32
			0x60, 0, 1, 0x7f, // type 2: () -> i32
		)
		funcSec := bhSec(3, 3, 2, 1, 1)
		expSec := bhSec(7, 3,
			2, 's', 'r', 0x00, 0,
			4, 'l', 'o', 'o', 'p', 0x00, 1,
			4, 'l', 'e', 'a', 'f', 0x00, 2,
		)
		// func 0 ($sr): s = struct.new_default 0; return ref.is_null(s.f1) + s.f0
		bodySR := []byte{
			0xfb, 0x01, 0, 0x22, 0,
			0xfb, 0x02, 0, 1, 0xd1,
			0x20, 0, 0xfb, 0x02, 0, 0,
			0x6a,
		}
		// func 1 ($loop(n)): block { loop { i >= n -> br_if 1; acc += i; i++; i32.const 99 (discarded by br 0!); br 0 } }; return acc
		bodyLoop := []byte{
			0x02, 0x40, 0x03, 0x40,
			0x20, 1, 0x20, 0, 0x4e, 0x0d, 1, // if i >= n br 1
			0x20, 2, 0x20, 1, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x41, 11, // extra stack value discarded by stack-polymorphic `br 0`!
			0x0c, 0,
			0x0b, 0x0b,
			0x20, 2,
		}
		// func 2 ($leaf(n)): if n == 0 { i32.const 123 (discarded by return!); i32.const 7; return }; return leaf(n-1) + 1
		bodyLeaf := []byte{
			0x20, 0, 0x45, 0x04, 0x40,
			0x41, 13, // extra stack value discarded by stack-polymorphic `return`!
			0x41, 7, 0x0f,
			0x0b,
			0x20, 0, 0x41, 1, 0x6b, 0x10, 2, 0x41, 1, 0x6a,
		}
		codeSec := bhSec(10, append(append(append([]byte{3},
			bhFuncBody([]byte{1, 1, 0x63, 0}, bodySR)...),
			bhFuncBody([]byte{1, 2, 0x7f}, bodyLoop)...),
			bhFuncBody([]byte{1, 6, 0x7f}, bodyLeaf)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			r0, err := inst.Invoke("sr")
			if err != nil || int32(r0[0]) != 1 {
				inst.Close()
				t.Fatalf("profile=%v sr: got %v err=%v want 1", prof, r0, err)
			}
			r1, err := inst.Invoke("loop", 10)
			if err != nil || int32(r1[0]) != 45 {
				inst.Close()
				t.Fatalf("profile=%v loop(10): got %v err=%v want 45", prof, r1, err)
			}
			r2, err := inst.Invoke("leaf", 5)
			inst.Close()
			if err != nil || int32(r2[0]) != 12 {
				t.Fatalf("profile=%v leaf(5): got %v err=%v want 12", prof, r2, err)
			}
		}
	})

	// 28. RailIR induction BCE must NOT mark backVal = phi + step non-negative
	// when guarded only by phi <s 0x7fffffff, because on the exiting iteration
	// phi = 0x7fffffff wraps backVal to 0x80000000 (-2147483648 <s arrLen).
	t.Run("RailIRBCEBackValWraparoundTraps", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 0, 1, 0x7f, // type 1: () -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// locals: 0 = (ref null 0) arr, 1 = i32 phi, 2 = i32 next, 3 = i32 acc
		// arr = array.new 0 (7, 4); phi = 0x7ffffffe;
		// loop: next = phi + 1; if (next <s array.len(arr)) { acc += arr[next] };
		//       cond = (phi <s 0x7fffffff); phi = next; br_if 0 cond
		body := []byte{
			0x41, 7, 0x41, 4, 0xfb, 0x06, 0, 0x21, 0, // arr = array.new 0 (7, 4)
			0x41, 0xfe, 0xff, 0xff, 0xff, 0x07, 0x21, 1, // phi = 0x7ffffffe
			0x03, 0x40,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 2, // next = phi + 1
			0x20, 2, 0x20, 0, 0xfb, 0x0f, 0x48, // next <s array.len(arr)
			0x04, 0x40,
			0x20, 3, 0x20, 0, 0x20, 2, 0xfb, 0x0b, 0, 0x6a, 0x21, 3, // acc += arr[next]
			0x0b,
			0x20, 1, 0x41, 0xff, 0xff, 0xff, 0xff, 0x07, 0x48, // phi <s 0x7fffffff
			0x20, 2, 0x21, 1, // phi = next
			0x0d, 0, // br_if 0
			0x0b,
			0x20, 3,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{2, 1, 0x63, 0, 3, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			_, err = inst.Invoke("run")
			inst.Close()
			var trap *TrapError
			if err == nil || !errors.As(err, &trap) || (trap.Code != TrapBuiltin && trap.Code != TrapCastFailure && trap.Code != TrapTableOutOfBounds) {
				t.Fatalf("profile=%v wraparound access: got err=%v, want array OOB trap", prof, err)
			}
		}
	})

	// 29. RailIR call_ref must respect declared ref-typed exception tags
	// (which force wrapper-ABI funcref entries at instantiation) and must
	// respect WithOptimization("reg-abi", false).
	t.Run("RailIRCallRefWithRefTypedTagAndNoRegABI", func(t *testing.T) {
		// type 0: (struct (field (mut i32)))
		// type 1: (func (param i32) (result i32))
		// type 2: (func (param anyref)) — tag signature
		typeSec := bhSec(1, 3,
			0x5f, 1, 0x7f, 1,
			0x60, 1, 0x7f, 1, 0x7f,
			0x60, 1, 0x6e, 0,
		)
		funcSec := bhSec(3, 2, 1, 1)
		// tag section (13): 1 tag with attr=0, typeidx=2
		tagSec := bhSec(13, 1, 0x00, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 1)
		// declarative elem section (9): flags=3 (declarative), elemkind=0x00, vec=[0]
		elemSec := bhSec(9, 1, 0x03, 0x00, 1, 0)
		// func 0 ($callee(x)): struct.new 0 (x + 1); struct.get 0 0
		bodyCallee := []byte{
			0x20, 0, 0x41, 1, 0x6a, 0xfb, 0x00, 0, 0xfb, 0x02, 0, 0,
		}
		// func 1 ($run(n)): loop i < n { acc += call_ref 1 (i, ref.func 0); i++ }; return acc
		bodyRun := []byte{
			0xd2, 0, 0x21, 3, // local 3 = ref.func 0
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x48,
			0x04, 0x40,
			0x20, 2, 0x20, 1, 0x20, 3, 0x14, 1, 0x6a, 0x21, 2,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b,
			0x0b,
			0x20, 2,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{0}, bodyCallee)...),
			bhFuncBody([]byte{2, 2, 0x7f, 1, 0x63, 1}, bodyRun)...)...)
		mod := bhMod(typeSec, funcSec, tagSec, expSec, elemSec, codeSec)

		ehGCFeats := gcFeats | CoreFeatureExceptionHandling
		for _, disableRegABI := range []bool{false, true} {
			cfg := NewRuntimeConfig().WithFeatures(ehGCFeats)
			if disableRegABI {
				cfg = cfg.WithOptimization("reg-abi", false)
			}
			c, err := Compile(cfg, mod)
			if err != nil {
				t.Fatalf("compile (disableRegABI=%v): %v", disableRegABI, err)
			}
			for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
				inst, err := Instantiate(c, InstantiateOptions{
					GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
				})
				if err != nil {
					c.Close()
					t.Fatalf("instantiate %v (disableRegABI=%v): %v", prof, disableRegABI, err)
				}
				res, err := inst.Invoke("run", 20)
				inst.Close()
				// sum_{i=0..19} (i + 1) = 210
				if err != nil || int32(res[0]) != 210 {
					c.Close()
					t.Fatalf("profile=%v disableRegABI=%v: got %v err=%v want 210", prof, disableRegABI, res, err)
				}
			}
			c.Close()
		}
	})

	// 30. Non-final concrete ref.test and ref.cast under heavy register pressure
	// must never emit eviction spill STRs after forward conditional branches.
	t.Run("NonFinalSubtypeRefTestCastUnderRegPressure", func(t *testing.T) {
		// type 0: (sub (struct (field (mut i32))))
		// type 1: (sub 0 (struct (field (mut i32)) (field (mut i32))))
		// type 2: (func (param i32) (result i64))
		typeSec := bhSec(1, 3,
			0x50, 0, 0x5f, 1, 0x7f, 1,
			0x50, 1, 0, 0x5f, 2, 0x7f, 1, 0x7f, 1,
			0x60, 1, 0x7f, 1, 0x7e,
		)
		funcSec := bhSec(3, 1, 2)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// local 0: i32 mode (0=null, 1=i31, 2=Base, 3=Sub)
		// local 1: anyref obj
		// Push 8 live computed i64 temps on the operand stack BEFORE executing
		// ref.test (ref 0) and ref.cast (ref null 0), then sum all 8 + test/cast result.
		var body []byte
		// Build obj in local 1 based on mode:
		body = append(body,
			0x20, 0, 0x41, 1, 0x46, 0x04, 0x40, 0x41, 5, 0xfb, 0x1c, 0x21, 1, 0x0b, // mode==1: i31(5)
			0x20, 0, 0x41, 2, 0x46, 0x04, 0x40, 0x41, 10, 0xfb, 0x00, 0, 0x21, 1, 0x0b, // mode==2: Base(10)
			0x20, 0, 0x41, 3, 0x46, 0x04, 0x40, 0x41, 20, 0x41, 30, 0xfb, 0x00, 1, 0x21, 1, 0x0b, // mode==3: Sub(20,30)
		)
		// Push 8 non-constant i64 values on stack (occupying all GP alloc regs):
		for k := byte(1); k <= 8; k++ {
			body = append(body, 0x20, 0, 0xad, 0x42, k*5, 0x7c) // i64.extend_i32_u(mode) + k*5
		}
		// Under full GP reg pressure: ref.test (ref 0) on local 1!
		body = append(body, 0x20, 1, 0xfb, 0x14, 0, 0xad) // i64(ref.test (ref 0) obj)
		// Add 1000 if ref.test passed, else check mode==0 and also run ref.cast (ref null 0) under pressure:
		body = append(body, 0x20, 0, 0x41, 1, 0x47, 0x04, 0x7e) // if mode != 1 (so null, Base, or Sub -> cast (ref null 0) succeeds!)
		// Push 6 more live i64 values inside the branch for ref.cast pressure:
		for k := byte(1); k <= 6; k++ {
			body = append(body, 0x20, 0, 0xad, 0x42, k, 0x7c)
		}
		body = append(body,
			0x20, 1, 0xfb, 0x17, 0, // ref.cast (ref null 0) obj
			0xd1, 0xad, // i64(ref.is_null(casted))
		)
		for k := 0; k < 6; k++ {
			body = append(body, 0x7c)
		}
		body = append(body, 0x05, 0x42, 0, 0x0b)
		// Sum top + 8 live i64 values:
		for k := 0; k < 9; k++ {
			body = append(body, 0x7c)
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{1, 1, 0x6e}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			for mode := int64(0); mode <= 3; mode++ {
				res, err := inst.Invoke("run", uint64(mode))
				if err != nil {
					inst.Close()
					t.Fatalf("profile=%v mode=%d: %v", prof, mode, err)
				}
				baseSum := int64(0)
				for k := int64(1); k <= 8; k++ {
					baseSum += mode + k*5
				}
				testBit := int64(0)
				if mode == 2 || mode == 3 {
					testBit = 1
				}
				castSum := int64(0)
				if mode != 1 {
					for k := int64(1); k <= 6; k++ {
						castSum += mode + k
					}
					if mode == 0 {
						castSum += 1 // ref.is_null == 1
					}
				}
				want := baseSum + testBit + castSum
				if int64(res[0]) != want {
					inst.Close()
					t.Fatalf("profile=%v mode=%d: got %d, want %d", prof, mode, int64(res[0]), want)
				}
			}
			inst.Close()
		}
	})

	// 31. Clobbering X15 (via struct.set on another local) between `ref.test` and
	// `if` must invalidate v6LastRefTestX15 so the then-arm dereferences $a, not $b.
	t.Run("RefTestX15CacheInvalidatedBeforeIf", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x7f, 1, // type 0: (struct (field (mut i32)))
			0x60, 0, 1, 0x7f, // type 1: () -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// local 0: anyref $a = struct.new 0 (11)
		// local 1: (ref null 0) $b = struct.new 0 (22)
		// local.get $a; ref.test (ref 0)   ;; caches $a in X15, sets v6LastRefTestX15
		// local.get $b; i32.const 99; struct.set 0 0 ;; overwrites X15 with $b!
		// if (result i32) { local.get $a; ref.cast (ref 0); struct.get 0 0 } else { -1 }
		body := []byte{
			0x41, 11, 0xfb, 0x00, 0, 0x21, 0,
			0x41, 22, 0xfb, 0x00, 0, 0x21, 1,
			0x20, 0, 0xfb, 0x14, 0, // ref.test (ref 0) $a -> leaves 1 on stack
			0x20, 1, 0x41, 0xe3, 0x00, 0xfb, 0x05, 0, 0, // struct.set 0 0 ($b, 99)
			0x04, 0x7f,
			0x20, 0, 0xfb, 0x16, 0, 0xfb, 0x02, 0, 0, // must load $a.f0 == 11, NOT $b.f0 == 99!
			0x05,
			0x41, 0x7f, // -1
			0x0b,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{2, 1, 0x6e, 1, 0x63, 0}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			res, err := inst.Invoke("run")
			inst.Close()
			if err != nil || int32(res[0]) != 11 {
				t.Fatalf("profile=%v: got %v err=%v want 11", prof, res, err)
			}
		}
	})

	// 32. Loop array hoisting must not attribute an array.get to a never-dereferenced
	// null array local popped by local.set $any_tmp, and must not hoist a null trap
	// ahead of an earlier integer divide-by-zero trap.
	t.Run("LoopArrayHoistNeverDerefNullAndTrapOrder", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 0, 1, 0x7f, // type 1: () -> i32
		)
		funcSec := bhSec(3, 2, 1, 1)
		expSec := bhSec(7, 2,
			8, 'n', 'o', '_', 'd', 'e', 'r', 'e', 'f', 0x00, 0,
			10, 't', 'r', 'a', 'p', '_', 'o', 'r', 'd', 'e', 'r', 0x00, 1,
		)
		// func 0 ($no_deref):
		//   local 0: (ref null 0) $live = array.new 0 (42, 4)
		//   local 1: (ref null 0) $null_arr = null
		//   local 2: anyref $any_tmp
		//   local 3: i32 $res
		//   loop { local.get $live; local.get $null_arr; local.set $any_tmp; i32.const 0; array.get 0; local.set $res }
		//   return $res
		bodyNoDeref := []byte{
			0x41, 42, 0x41, 4, 0xfb, 0x06, 0, 0x21, 0,
			0x03, 0x40,
			0x20, 0, // push $live
			0x20, 1, // push $null_arr
			0x21, 2, // pop $null_arr into anyref $any_tmp!
			0x41, 0, // index 0
			0xfb, 0x0b, 0, // array.get 0 ($live, 0) -> 42
			0x21, 3,
			0x0b,
			0x20, 3,
		}
		// func 1 ($trap_order):
		//   local 0: (ref null 0) $null_arr = null
		//   loop { (i32.div_s (i32.const 1) (i32.const 0)); drop; (array.get 0 (local.get $null_arr) (i32.const 0)); drop }
		bodyTrapOrder := []byte{
			0x03, 0x40,
			0x41, 1, 0x41, 0, 0x6d, 0x1a, // 1 / 0 -> MUST trap TrapIntegerDivideByZero first!
			0x20, 0, 0x41, 0, 0xfb, 0x0b, 0, 0x1a,
			0x0b,
			0x41, 0,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{3, 2, 0x63, 0, 1, 0x6e, 1, 0x7f}, bodyNoDeref)...),
			bhFuncBody([]byte{1, 1, 0x63, 0}, bodyTrapOrder)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			r0, err := inst.Invoke("no_deref")
			if err != nil || int32(r0[0]) != 42 {
				inst.Close()
				t.Fatalf("profile=%v no_deref: got %v err=%v want 42", prof, r0, err)
			}
			_, err = inst.Invoke("trap_order")
			inst.Close()
			var trap *TrapError
			if err == nil || !errors.As(err, &trap) || trap.Code != TrapDivZero {
				t.Fatalf("profile=%v trap_order: got err=%v, want TrapDivZero", prof, err)
			}
		}
	})

	// 33. branchToFrame into a ctrlRegMerge1 block must flush deferred stMemRef
	// loads below the branched value BEFORE writing merge register X15/X0.
	t.Run("BranchToFrameRegMerge1DeferredLoadX15", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5f, 1, 0x7f, 1, // type 0: unused GC struct so GC codegen paths are active
			0x60, 2, 0x7f, 0x7e, 1, 0x7e, // type 1: (addr i32, retVal i64) -> i64
		)
		funcSec := bhSec(3, 1, 1)
		memSec := bhSec(5, 1, 0x00, 1) // 1 page (64 KiB)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// (block (result i64)
		//   6 live computed i64 temps occupying X9..X14,
		//   deferred (i32.load offset=4 (i32.add (local.get 0) (i32.const 0))) occupying X15,
		//   (local.get 1)
		//   (br 0))
		body := []byte{0x02, 0x7e}
		for k := byte(1); k <= 6; k++ {
			body = append(body, 0x20, 0, 0xad, 0x42, k, 0x7c)
		}
		body = append(body,
			0x20, 0, 0x41, 0, 0x6a, // addr + 0 -> materialized into X15 for deferred stMemRef
			0x28, 0x02, 0x04, // i32.load align=4 offset=4
			0x20, 1, // branch value (retVal)
			0x0c, 0, // br 0
			0x0b,
		)
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, body)...)...)
		mod := bhMod(typeSec, funcSec, memSec, expSec, codeSec)

		boundsModes := []BoundsCheckMode{BoundsChecksExplicit}
		if guardPageBuilt {
			boundsModes = append(boundsModes, BoundsChecksSignalsBased)
		}
		for _, bounds := range boundsModes {
			cfg := NewRuntimeConfig().WithFeatures(gcFeats).WithBoundsChecks(bounds)
			c, err := Compile(cfg, mod)
			if err != nil {
				t.Fatalf("compile (bounds=%v): %v", bounds, err)
			}
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: GCProfileSluice, VerifyAfterCollect: true},
			})
			if err != nil {
				c.Close()
				t.Fatalf("instantiate (bounds=%v): %v", bounds, err)
			}
			// Valid address + large 64-bit retVal (would SIGSEGV if X15 was clobbered before stMemRef load!)
			const wantVal = uint64(0x123456789ABCDEF0)
			res, err := inst.Invoke("run", 0, wantVal)
			if err != nil || res[0] != wantVal {
				inst.Close()
				c.Close()
				t.Fatalf("bounds=%v valid load: got %#x err=%v want %#x", bounds, res, err, wantVal)
			}
			// OOB address (65536) + retVal = 0 (would silently succeed if X15 was overwritten with 0 before load!)
			_, err = inst.Invoke("run", 0x10000, 0)
			inst.Close()
			c.Close()
			var trap *TrapError
			if err == nil || !errors.As(err, &trap) || (trap.Code != TrapLinMemOutOfBounds && trap.Code != TrapLinkedMemOutOfBounds) {
				t.Fatalf("bounds=%v oob load: got err=%v, want linear memory OOB trap", bounds, err)
			}
		}
	})

	// 34. Reentrant host callback returning GC refs (outer -> host -> inner -> ref),
	// concurrent ReleaseGCRef during Dredge execution (zero AB-BA deadlock), and
	// sibling Instance.Close on a shared Runtime (zero race / use-after-unmap).
	t.Run("ReentrantRefReturnConcurrentReleaseAndSharedClose", func(t *testing.T) {
		if goruntime.Compiler == "tinygo" {
			t.Skip("TinyGo fixed goroutine stacks overflow on deeply reentrant Wasm->host->Wasm->GC frames")
		}
		// type 0: (struct (field (mut i32)))
		// type 1: (func (param i32) (result (ref 0)))
		// type 2: (func (param (ref 0)) (result i32))
		// type 3: (func (param i32) (result i32))
		typeSec := bhSec(1, 4,
			0x5f, 1, 0x7f, 1,
			0x60, 1, 0x7f, 1, 0x64, 0,
			0x60, 1, 0x64, 0, 1, 0x7f,
			0x60, 1, 0x7f, 1, 0x7f,
		)
		// import 0: env.cb (type 3: i32 -> i32)
		impSec := bhSec(2, 1, 3, 'e', 'n', 'v', 2, 'c', 'b', 0x00, 3)
		// local funcs: 1=inner(type 1), 2=outer(type 1), 3=read(type 2), 4=churn(type 3)
		funcSec := bhSec(3, 4, 1, 1, 2, 3)
		expSec := bhSec(7, 4,
			5, 'i', 'n', 'n', 'e', 'r', 0x00, 1,
			5, 'o', 'u', 't', 'e', 'r', 0x00, 2,
			4, 'r', 'e', 'a', 'd', 0x00, 3,
			5, 'c', 'h', 'u', 'r', 'n', 0x00, 4,
		)
		// inner(x): allocate 500 structs then return struct.new 0 (x + 100)
		bodyInner := []byte{
			0x03, 0x40, 0x20, 1, 0x41, 0xf4, 0x03, 0x48, 0x04, 0x40,
			0x20, 1, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 1, 0x0b, 0x0b,
			0x20, 0, 0x41, 0xe4, 0x00, 0x6a, 0xfb, 0x00, 0,
		}
		// outer(x): a = struct.new 0 (x); y = call cb(x); return struct.new 0 (a.f0 + y)
		bodyOuter := []byte{
			0x20, 0, 0xfb, 0x00, 0, 0x21, 1,
			0x20, 0, 0x10, 0, 0x21, 2,
			0x20, 1, 0xd4, 0xfb, 0x02, 0, 0, 0x20, 2, 0x6a, 0xfb, 0x00, 0,
		}
		// read(s): s.f0
		bodyRead := []byte{0x20, 0, 0xfb, 0x02, 0, 0}
		// churn(n): alloc n structs
		bodyChurn := []byte{
			0x03, 0x40, 0x20, 1, 0x20, 0, 0x48, 0x04, 0x40,
			0x20, 1, 0xfb, 0x00, 0, 0x1a,
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1, 0x0c, 1, 0x0b, 0x0b,
			0x20, 0,
		}
		codeSec := bhSec(10, append(append(append(append([]byte{4},
			bhFuncBody([]byte{1, 1, 0x7f}, bodyInner)...),
			bhFuncBody([]byte{2, 1, 0x63, 0, 1, 0x7f}, bodyOuter)...),
			bhFuncBody([]byte{0}, bodyRead)...),
			bhFuncBody([]byte{1, 1, 0x7f}, bodyChurn)...)...)
		mod := bhMod(typeSec, impSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge} {
			var inst *Instance
			var cbErr error
			imports := NewImports()
			imports.HostFunc("env", "cb", CallerHostCallFunc(func(caller Caller, hc HostCall) {
				x := hc.I32(0)
				r, err := inst.InvokeFromHost(context.Background(), caller, "inner", uint64(uint32(x)))
				if err != nil {
					cbErr = err
					hc.SetI32(0, -1)
					return
				}
				innerTok := r[0]
				rv, err := inst.InvokeFromHost(context.Background(), caller, "read", innerTok)
				_ = inst.ReleaseGCRef(GCRef{token: innerTok})
				if err != nil {
					cbErr = err
					hc.SetI32(0, -2)
					return
				}
				hc.SetI32(0, int32(rv[0]))
			}))
			inst, err = Instantiate(c, InstantiateOptions{
				Imports: imports,
				GC:      GCConfig{Profile: prof, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			// Part A: Reentrant host callback returning non-null GC refs on both inner & outer.
			var held []GCRef
			for iter := int32(1); iter <= 8; iter++ {
				res, err := inst.InvokeValues(context.Background(), "outer", ValueI32(iter))
				if err != nil || cbErr != nil {
					inst.Close()
					t.Fatalf("profile=%v iter=%d: err=%v cbErr=%v", prof, iter, err, cbErr)
				}
				ref := res[0].GCRef()
				held = append(held, ref)
				rv, err := inst.InvokeValues(context.Background(), "read", ValueGCRef(ref))
				if err != nil || rv[0].I32() != iter+(iter+100) {
					inst.Close()
					t.Fatalf("profile=%v iter=%d read: got %v err=%v want %d", prof, iter, rv, err, iter+(iter+100))
				}
			}
			// Part B: Concurrent ReleaseGCRef while main goroutine runs churn (tests AB-BA deadlock & race).
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, ref := range held {
					_ = inst.ReleaseGCRef(ref)
				}
			}()
			for k := 0; k < 4; k++ {
				if _, err := inst.Invoke("churn", 1500); err != nil {
					t.Errorf("profile=%v concurrent churn: %v", prof, err)
				}
			}
			wg.Wait()
			inst.Close()
		}

		// Part C: Shared Runtime closing sibling instA while instB runs under Dredge.
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()
		rtMod, err := rt.Compile(mod)
		if err != nil {
			t.Fatalf("rt.Compile: %v", err)
		}
		defer rtMod.Close()
		noopImp := NewImports()
		noopImp.HostFunc("env", "cb", func(x int32) int32 { return x })
		gcOpt := WithGC(GCConfig{Profile: GCProfileDredge, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true})
		instB, err := rt.Instantiate(context.Background(), rtMod, WithImports(noopImp), gcOpt)
		if err != nil {
			t.Fatalf("shared instB: %v", err)
		}
		defer instB.Close()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 6; k++ {
				instA, err := rt.Instantiate(context.Background(), rtMod, WithImports(noopImp), gcOpt)
				if err != nil {
					t.Errorf("shared instA %d: %v", k, err)
					return
				}
				instA.Close()
			}
		}()
		for k := 0; k < 6; k++ {
			if _, err := instB.Invoke("churn", 1500); err != nil {
				t.Fatalf("shared instB churn %d: %v", k, err)
			}
		}
		wg.Wait()
	})

	// 35. RailIR BCE must require single-predecessor header successor before trusting
	// a top-tested loop guard (multi-pred merge block could bypass the check).
	t.Run("RailIRBCEMultiPredHeaderSuccNotEliminated", func(t *testing.T) {
		typeSec := bhSec(1, 2,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (limit i32) -> i32
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0x00, 0)
		// local 0: limit, local 1: arr, local 2: i, local 3: acc
		// arr = array.new 0 (0, 1); i = 0x7ffffffe;
		// loop $L:
		//   block $skip: br_if $skip (i <s 10); array.set arr 0 i; end
		//   if (i <s array.len(arr)) { acc += array.get arr i }
		//   i += 1; br_if $L (i != limit)
		body := []byte{
			0x41, 0, 0x41, 1, 0xfb, 0x06, 0, 0x21, 1,
			0x41, 0xfe, 0xff, 0xff, 0xff, 0x07, 0x21, 2, // i = 0x7ffffffe
			0x03, 0x40,
			0x02, 0x40,
			0x20, 2, 0x41, 10, 0x48, 0x0d, 0, // br_if $skip (i <s 10)
			0x20, 1, 0x41, 0, 0x20, 2, 0xfb, 0x0e, 0, // array.set arr 0 i
			0x0b,
			0x20, 2, 0x20, 1, 0xfb, 0x0f, 0x48, // i <s array.len(arr)
			0x04, 0x40,
			0x20, 3, 0x20, 1, 0x20, 2, 0xfb, 0x0b, 0, 0x6a, 0x21, 3,
			0x0b,
			0x20, 2, 0x41, 1, 0x6a, 0x22, 2,
			0x20, 0, 0x47, 0x0d, 0,
			0x0b,
			0x20, 3,
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody([]byte{2, 1, 0x63, 0, 2, 0x7f}, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			// limit = -2147483647 (0x80000001): iter 0 (0x7ffffffe), iter 1 (0x7fffffff), iter 2 (-0x80000000 <s 1) -> MUST trap OOB!
			_, err = inst.Invoke("run", uint64(uint32(0x80000001)))
			inst.Close()
			var trap *TrapError
			if err == nil || !errors.As(err, &trap) || (trap.Code != TrapBuiltin && trap.Code != TrapCastFailure && trap.Code != TrapTableOutOfBounds) {
				t.Fatalf("profile=%v multi-pred merge wraparound: got err=%v, want array OOB trap", prof, err)
			}
		}
	})

	// 36. Loop array hoisting must not trust stale v6ArrLenLocal after dropped
	// array.new_default + ref.null, and must clear prevLocalGet for array locals >= 64.
	t.Run("LoopArrayHoistStaleArrLenAndHighLocalIndex", func(t *testing.T) {
		typeSec := bhSec(1, 3,
			0x5e, 0x7f, 1, // type 0: (array (mut i32))
			0x60, 1, 0x7f, 1, 0x7f, // type 1: (i32) -> i32
			0x60, 0, 1, 0x7f, // type 2: () -> i32
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 2,
			5, 's', 't', 'a', 'l', 'e', 0x00, 0,
			7, 'h', 'i', 'g', 'h', 'i', 'd', 'x', 0x00, 1,
		)
		// func 0 ($stale(len)):
		//   drop(array.new_default 0 len); local.set $x (ref.null 0);
		//   loop { if len { drop(array.get 0 $x 0) } }; return 42
		bodyStale := []byte{
			0x20, 0, 0xfb, 0x07, 0, 0x1a,
			0xd0, 0, 0x21, 1,
			0x03, 0x40,
			0x20, 0, 0x04, 0x40,
			0x20, 1, 0x41, 0, 0xfb, 0x0b, 0, 0x1a,
			0x0b,
			0x0b,
			0x41, 42,
		}
		// func 1 ($highidx()): 65 locals: 0=(ref null 0) null, 1..63=i32, 64=(ref null 0) [42]
		//   local 64 = array.new 0 (42, 1);
		//   loop { local.get 0; local.get 64; i32.const 0; array.get 0; local.set 1; drop }
		//   return local 1
		bodyHigh := []byte{
			0x41, 42, 0x41, 1, 0xfb, 0x06, 0, 0x21, 64,
			0x03, 0x40,
			0x20, 0,
			0x20, 64,
			0x41, 0,
			0xfb, 0x0b, 0,
			0x21, 1,
			0x1a,
			0x0b,
			0x20, 1,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{1, 1, 0x63, 0}, bodyStale)...),
			bhFuncBody([]byte{3, 1, 0x63, 0, 63, 0x7f, 1, 0x63, 0}, bodyHigh)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			r0, err := inst.Invoke("stale", 0)
			if err != nil || int32(r0[0]) != 42 {
				inst.Close()
				t.Fatalf("profile=%v stale(0): got %v err=%v want 42", prof, r0, err)
			}
			r1, err := inst.Invoke("highidx")
			inst.Close()
			if err != nil || int32(r1[0]) != 42 {
				t.Fatalf("profile=%v highidx: got %v err=%v want 42", prof, r1, err)
			}
		}
	})

	// 37. CloneGCRefFrom under ModeDredge must hold Store.mu across the full
	// graph allocation, field population, and result publication sequence.
	t.Run("CloneGCRefFromUnderConcurrentDredge", func(t *testing.T) {
		// type 0: (struct (field (mut i32)) (field (mut (ref null 0))))
		// type 1: (func (param i32) (result (ref 0)))
		// type 2: (func (param (ref 0)) (result i32))
		typeSec := bhSec(1, 3,
			0x5f, 2, 0x7f, 1, 0x63, 0, 1,
			0x60, 1, 0x7f, 1, 0x64, 0,
			0x60, 1, 0x64, 0, 1, 0x7f,
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 2,
			5, 'b', 'u', 'i', 'l', 'd', 0x00, 0,
			3, 's', 'u', 'm', 0x00, 1,
		)
		// build(n): build linked list of n nodes (val = 1..n)
		bodyBuild := []byte{
			0x41, 1, 0x21, 1, // i = 1
			0x03, 0x40,
			0x20, 1, 0x20, 0, 0x4c, // i <= n
			0x04, 0x40,
			0x20, 1, 0x20, 2, 0xfb, 0x00, 0, 0x21, 2, // head = struct.new 0 (i, head)
			0x20, 1, 0x41, 1, 0x6a, 0x21, 1,
			0x0c, 1,
			0x0b, 0x0b,
			0x20, 2, 0xd4,
		}
		// sum(node): sum list values
		bodySum := []byte{
			0x20, 0, 0x21, 1,
			0x03, 0x40,
			0x20, 1, 0xd1, 0x45, // !is_null
			0x04, 0x40,
			0x20, 2, 0x20, 1, 0xd4, 0xfb, 0x02, 0, 0, 0x6a, 0x21, 2,
			0x20, 1, 0xd4, 0xfb, 0x02, 0, 1, 0x21, 1,
			0x0c, 1,
			0x0b, 0x0b,
			0x20, 2,
		}
		codeSec := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{2, 1, 0x7f, 1, 0x63, 0}, bodyBuild)...),
			bhFuncBody([]byte{2, 1, 0x63, 0, 1, 0x7f}, bodySum)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		rtSrc := NewRuntime(WithRuntimeConfig(cfg))
		defer rtSrc.Close()
		rtDst := NewRuntime(WithRuntimeConfig(cfg))
		defer rtDst.Close()
		mSrc, err := rtSrc.Compile(mod)
		if err != nil {
			t.Fatalf("compile src: %v", err)
		}
		defer mSrc.Close()
		mDst, err := rtDst.Compile(mod)
		if err != nil {
			t.Fatalf("compile dst: %v", err)
		}
		defer mDst.Close()
		gcOpt := WithGC(GCConfig{Profile: GCProfileDredge, NurseryBytes: 32768, ForceMajorEveryMinor: true, VerifyAfterCollect: true})
		src, err := rtSrc.Instantiate(context.Background(), mSrc, gcOpt)
		if err != nil {
			t.Fatalf("src instantiate: %v", err)
		}
		defer src.Close()
		dst, err := rtDst.Instantiate(context.Background(), mDst, gcOpt)
		if err != nil {
			t.Fatalf("dst instantiate: %v", err)
		}
		defer dst.Close()

		const n = 400
		r1, err := src.InvokeValues(context.Background(), "build", ValueI32(n))
		if err != nil {
			t.Fatalf("src build: %v", err)
		}
		srcRef := r1[0].GCRef()
		for iter := 0; iter < 5; iter++ {
			cloned, err := dst.CloneGCRefFrom(src, srcRef)
			if err != nil {
				t.Fatalf("iter %d CloneGCRefFrom: %v", iter, err)
			}
			r2, err := dst.InvokeValues(context.Background(), "sum", ValueGCRef(cloned))
			_ = dst.ReleaseGCRef(cloned)
			if err != nil || r2[0].I32() != n*(n+1)/2 {
				t.Fatalf("iter %d sum: got %v err=%v want %d", iter, r2, err, n*(n+1)/2)
			}
		}
	})

	// 38. Non-sync anyref pass-through module sharing a GC domain with a producer
	// (via an imported anyref global, with no 0xfb opcodes) must not overwrite
	// returned anyrefs with null when v6PendingCaptured is false.
	t.Run("AnyRefPassThroughNonSyncInSharedRuntime", func(t *testing.T) {
		// Producer module: type 0 = (struct (field i32)), global 0 = (mut anyref),
		// export make(i32)->(ref 0), read((ref 0))->i32, g
		prodType := bhSec(1, 3,
			0x5f, 1, 0x7f, 0,
			0x60, 1, 0x7f, 1, 0x64, 0,
			0x60, 1, 0x64, 0, 1, 0x7f,
		)
		prodFunc := bhSec(3, 2, 1, 2)
		prodGlob := bhSec(6, 1, 0x6e, 1, 0xd0, 0x6e, 0x0b)
		prodExp := bhSec(7, 3,
			4, 'm', 'a', 'k', 'e', 0x00, 0,
			4, 'r', 'e', 'a', 'd', 0x00, 1,
			1, 'g', 0x03, 0,
		)
		prodCode := bhSec(10, append(append([]byte{2},
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0xfb, 0x00, 0})...),
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0xfb, 0x02, 0, 0})...)...)
		prodMod := bhMod(prodType, prodFunc, prodGlob, prodExp, prodCode)

		// Pass-through module: declares a GC struct type so it joins the shared
		// Runtime GC domain, but has NO 0xfb opcodes in its body -> syncMode == false!
		passType := bhSec(1, 2, 0x5f, 1, 0x7f, 0, 0x60, 1, 0x6e, 1, 0x6e) // type 0 = struct, type 1 = (anyref) -> anyref
		passImp := bhSec(2, 1, 1, 'p', 1, 'g', 0x03, 0x6e, 1)
		passFunc := bhSec(3, 1, 1)
		passExp := bhSec(7, 1, 2, 'i', 'd', 0x00, 0)
		passCode := bhSec(10, append([]byte{1}, bhFuncBody([]byte{0}, []byte{0x20, 0, 0x24, 0, 0x23, 0})...)...)
		passMod := bhMod(passType, passImp, passFunc, passExp, passCode)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			rt := NewRuntime(WithRuntimeConfig(cfg))
			mProd, err := rt.Compile(prodMod)
			if err != nil {
				rt.Close()
				t.Fatalf("compile prod %v: %v", prof, err)
			}
			mPass, err := rt.Compile(passMod)
			if err != nil {
				mProd.Close()
				rt.Close()
				t.Fatalf("compile pass %v: %v", prof, err)
			}
			gcOpt := WithGC(GCConfig{Profile: prof, VerifyAfterCollect: true})
			instProd, err := rt.Instantiate(context.Background(), mProd, gcOpt)
			if err != nil {
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("inst prod %v: %v", prof, err)
			}
			gExp, err := instProd.ExportedGlobalObject("g")
			if err != nil {
				instProd.Close()
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("instProd.ExportedGlobalObject(g): %v", err)
			}
			imp := NewImports()
			imp.Global("p", "g", gExp)
			instPass, err := rt.Instantiate(context.Background(), mPass, WithImports(imp), gcOpt)
			if err != nil {
				instProd.Close()
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("inst pass %v: %v", prof, err)
			}
			// Non-sync pass-through of i31ref (0x9b != 0) when in.gc.V6Store() != nil and
			// in.syncMode == false must not overwrite the returned ref with null.
			const i31Bits = uint64((77 << 1) | 1)
			rI31, err := instPass.Invoke("id", i31Bits)
			if err != nil {
				instPass.Close()
				instProd.Close()
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("profile=%v id(i31(77)): %v", prof, err)
			}
			if len(rI31) != 1 || rI31[0] != i31Bits {
				instPass.Close()
				instProd.Close()
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("profile=%v id(i31(77)): got %#x, want %#x", prof, rI31, i31Bits)
			}
			// And passing a heap ref via prodMod still works cleanly on the shared Runtime.
			r1, err := instProd.InvokeValues(context.Background(), "make", ValueI32(77))
			if err != nil {
				instPass.Close()
				instProd.Close()
				mPass.Close()
				mProd.Close()
				rt.Close()
				t.Fatalf("profile=%v make: %v", prof, err)
			}
			r3, err := instProd.InvokeValues(context.Background(), "read", r1[0])
			instPass.Close()
			instProd.Close()
			mPass.Close()
			mProd.Close()
			rt.Close()
			if err != nil || r3[0].I32() != 77 {
				t.Fatalf("profile=%v read(make(77)): got %v err=%v want 77", prof, r3, err)
			}
		}
	})

	t.Run("PrivateImmutableTableWithEscapingRefExport", func(t *testing.T) {
		// Regression: when a module has a private immutable non-monomorphic table 0
		// AND exports a reference-typed function (making localFuncrefsMayEscape=true
		// at instantiation time), table 0 holds wrapper-ABI entries rather than
		// FuncRefEntryInternal. Both L1 and RailIR call_indirect must dispatch via
		// the home-tag check instead of calling the wrapper entry with register ABI.
		typeSec := bhSec(1, 3,
			0x60, 2, 0x7f, 0x7f, 1, 0x7f, // type 0: (i32, i32) -> i32
			0x60, 0, 1, 0x6f, // type 1: () -> externref
			0x60, 3, 0x7f, 0x7f, 0x7f, 1, 0x7f, // type 2: (i32, i32, i32) -> i32
		)
		funcSec := bhSec(3, 4, 0, 0, 1, 2)
		tableSec := bhSec(4, 1, 0x70, 0x00, 2) // private immutable funcref table[2]
		expSec := bhSec(7, 2,
			7, 'g', 'e', 't', '_', 'e', 'x', 't', 0, 2,
			8, 'd', 'i', 's', 'p', 'a', 't', 'c', 'h', 0, 3,
		)
		elemSec := bhSec(9, 1, 0x00, 0x41, 0, 0x0b, 2, 0, 1) // active table 0 @ 0: [func 0, func 1]
		codeSec := bhSec(10, append(append(append(append([]byte{4},
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0x20, 1, 0x6a})...), // func 0: a + b
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0x20, 1, 0x6b})...), // func 1: a - b
			bhFuncBody([]byte{0}, []byte{0xd0, 0x6f})...), // func 2: ref.null extern
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0x20, 1, 0x20, 2, 0x11, 0, 0})..., // func 3: call_indirect
		)...)
		mod := bhMod(typeSec, funcSec, tableSec, expSec, elemSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		inst, err := Instantiate(c)
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		r0, err := inst.Invoke("dispatch", 10, 3, 0)
		if err != nil || len(r0) != 1 || r0[0] != 13 {
			t.Fatalf("dispatch(10,3,0): got %v err=%v want 13", r0, err)
		}
		r1, err := inst.Invoke("dispatch", 10, 3, 1)
		if err != nil || len(r1) != 1 || r1[0] != 7 {
			t.Fatalf("dispatch(10,3,1): got %v err=%v want 7", r1, err)
		}
	})

	t.Run("BranchToFrameRegMerge1FuncRef", func(t *testing.T) {
		// Regression: condenseInto must materialize stFuncRef operands when a
		// branch edge or fallthrough merges a ref.func into a ctrlRegMerge1 block.
		typeSec := bhSec(1, 2,
			0x60, 1, 0x7f, 1, 0x7f, // type 0: (i32) -> i32
			0x60, 2, 0x7f, 0x7f, 1, 0x7f, // type 1: (i32, i32) -> i32
		)
		funcSec := bhSec(3, 3, 0, 0, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 2)
		elemSec := bhSec(9, 1, 0x03, 0x00, 2, 0, 1) // declarative funcref [0, 1]
		runBody := []byte{
			0x20, 1, // local.get 1 (arg for call_ref)
			0x02, 0x70, // block (result funcref)
			0x20, 0, // local.get 0 (selector)
			0x04, 0x40, // if
			0xd2, 0, // ref.func 0
			0x0c, 1, // br 1 (branchToFrame ctrlRegMerge1 with stFuncRef)
			0x0b,    // end if
			0xd2, 1, // ref.func 1
			0x0c, 0, // br 0 (branchToFrame ctrlRegMerge1 with stFuncRef)
			0x0b,          // end block
			0xfb, 0x16, 0, // ref.cast (ref 0)
			0x14, 0, // call_ref 0
		}
		codeSec := bhSec(10, append(append(append([]byte{3},
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0x41, 10, 0x6a})...),
			bhFuncBody([]byte{0}, []byte{0x20, 0, 0x41, 20, 0x6a})...),
			bhFuncBody([]byte{0}, runBody)...,
		)...)
		mod := bhMod(typeSec, funcSec, expSec, elemSec, codeSec)

		cfg := NewRuntimeConfig().WithFeatures(gcFeats)
		c, err := Compile(cfg, mod)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		defer c.Close()
		for _, prof := range []GCProfile{GCProfileSluice, GCProfileDredge, GCProfileBump} {
			inst, err := Instantiate(c, InstantiateOptions{
				GC: GCConfig{Profile: prof, VerifyAfterCollect: true},
			})
			if err != nil {
				t.Fatalf("instantiate %v: %v", prof, err)
			}
			r1, err := inst.Invoke("run", 1, 5)
			if err != nil || len(r1) != 1 || r1[0] != 15 {
				inst.Close()
				t.Fatalf("profile=%v run(1,5): got %v err=%v want 15", prof, r1, err)
			}
			r0, err := inst.Invoke("run", 0, 5)
			inst.Close()
			if err != nil || len(r0) != 1 || r0[0] != 25 {
				t.Fatalf("profile=%v run(0,5): got %v err=%v want 25", prof, r0, err)
			}
		}
	})
}
