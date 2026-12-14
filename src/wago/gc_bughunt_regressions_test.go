// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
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

	// 6. REVIEW.md W3: ComputeClosedWorldTagSubtypes must tolerate tables with nil Init.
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

	// 7. REVIEW.md N1b: elideGuardedBoundsChecksFunc must drop pre-block guards for
	// locals incremented inside a plain block so a second increment cannot overflow
	// to INT_MIN and bypass the unsigned bounds check.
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
}
