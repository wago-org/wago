// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import "testing"

// TestGCV128FastPath exercises v6 inline fast paths for 16-byte v128 GC arrays
// (array.new_default, array.new, array.set, array.get, and OOB trap fallback)
// and v128 struct fields (struct.set, struct.get).
func TestGCV128FastPath(t *testing.T) {
	gcFeats := CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences |
		CoreFeatureTailCall | CoreFeatureBulkMemoryOperations | CoreFeatureSIMD

	t.Run("ArrayDefaultSetGetAndOOB", func(t *testing.T) {
		// type 0: (array (mut v128))
		// type 1: (func (param i32) (result i64))  -- alloc_default(n), set(1, const), get(1) -> lo ^ hi
		// type 2: (func (param i32) (result i64))  -- alloc_default(2), get(idx) -> OOB when idx >= 2
		typeSec := bhSec(1, 3,
			0x5e, 0x7b, 0x01,
			0x60, 1, 0x7f, 1, 0x7e,
			0x60, 1, 0x7f, 1, 0x7e,
		)
		funcSec := bhSec(3, 2, 1, 2)
		expSec := bhSec(7, 2,
			5, 'r', 'o', 'u', 'n', 'd', 0, 0,
			3, 'o', 'o', 'b', 0, 1,
		)
		// local 1: (ref null 0) = 0x63 0x00
		// local 2: v128 = 0x7b
		roundLocals := []byte{2, 1, 0x63, 0x00, 1, 0x7b}
		roundBody := []byte{
			0x20, 0, // local.get 0 (n)
			0xfb, 0x07, 0, // array.new_default 0
			0x22, 1, // local.tee 1
			0x41, 1, // i32.const 1
			0xfd, 0x0c, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
			0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x12,
			0xfb, 0x0e, 0, // array.set 0
			// Verify slot 0 is zero-initialized and slot 1 has all 16 bytes.
			0x20, 1,
			0x41, 0,
			0xfb, 0x0b, 0, // array.get 0
			0x22, 2, // local.tee 2
			0xfd, 0x1d, 0, // i64x2.extract_lane 0 (expect 0)
			0x20, 2,
			0xfd, 0x1d, 1, // i64x2.extract_lane 1 (expect 0)
			0x84, // i64.or
			0x20, 1,
			0x41, 1,
			0xfb, 0x0b, 0, // array.get 0
			0x22, 2, // local.tee 2
			0xfd, 0x1d, 0, // lo = 0x8877665544332211
			0x20, 2,
			0xfd, 0x1d, 1, // hi = 0x12ffeeddccbbaa99
			0x85, // i64.xor
			0x84, // i64.or with zero check
		}
		oobBody := []byte{
			0x41, 2,
			0xfb, 0x07, 0, // array.new_default 0 (len=2)
			0x20, 0, // idx
			0xfb, 0x0b, 0, // array.get 0 -> traps when idx >= 2
			0xfd, 0x1d, 0,
		}
		codeSec := bhSec(10, append([]byte{2}, append(bhFuncBody(roundLocals, roundBody), bhFuncBody([]byte{0}, oobBody)...)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		want := uint64(0x8877665544332211) ^ uint64(0x12ffeeddccbbaa99)
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				for _, n := range []uint64{4, 64, 511, 1024} {
					res, err := inst.Invoke("round", n)
					if err != nil {
						t.Fatalf("round(%d) failed: %v", n, err)
					}
					if res[0] != want {
						t.Fatalf("round(%d) = 0x%016x, want 0x%016x", n, res[0], want)
					}
				}
				if _, err := inst.Invoke("oob", uint64(2)); err == nil {
					t.Fatalf("oob(2) succeeded, want trap")
				}
			})
		}
	})

	t.Run("StructV128SetGet", func(t *testing.T) {
		// type 0: (struct (field (mut i32)) (field (mut v128)))
		// type 1: (func (result i64))
		typeSec := bhSec(1, 2,
			0x5f, 2, 0x7f, 0x01, 0x7b, 0x01,
			0x60, 0, 1, 0x7e,
		)
		funcSec := bhSec(3, 1, 1)
		expSec := bhSec(7, 1, 3, 'r', 'u', 'n', 0, 0)
		locals := []byte{2, 1, 0x63, 0x00, 1, 0x7b}
		body := []byte{
			0xfb, 0x01, 0, // struct.new_default 0
			0x22, 0, // local.tee 0
			0x41, 42, // i32.const 42
			0xfb, 0x05, 0, 0, // struct.set 0 0
			0x20, 0,
			0xfd, 0x0c, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
			0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8,
			0xfb, 0x05, 0, 1, // struct.set 0 1
			0x20, 0,
			0xfb, 0x02, 0, 1, // struct.get 0 1
			0x22, 1, // local.tee 1
			0xfd, 0x1d, 0, // lo = 0x0807060504030201
			0x20, 1,
			0xfd, 0x1d, 1, // hi = 0xf8f7f6f5f4f3f2f1
			0x85, // i64.xor
			0x20, 0,
			0xfb, 0x02, 0, 0, // struct.get 0 0 (= 42)
			0xad, // i64.extend_i32_u
			0x7c, // i64.add
		}
		codeSec := bhSec(10, append([]byte{1}, bhFuncBody(locals, body)...)...)
		mod := bhMod(typeSec, funcSec, expSec, codeSec)
		want := (uint64(0x0807060504030201) ^ uint64(0xf8f7f6f5f4f3f2f1)) + 42
		for _, prof := range reviewTestProfiles() {
			t.Run(prof.name, func(t *testing.T) {
				c, inst := reviewInstantiate(t, mod, prof.profile, gcFeats)
				defer c.Close()
				defer inst.Close()
				res, err := inst.Invoke("run")
				if err != nil {
					t.Fatalf("run failed: %v", err)
				}
				if res[0] != want {
					t.Fatalf("got 0x%016x, want 0x%016x", res[0], want)
				}
			})
		}
	})
}
