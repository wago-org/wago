// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

func TestStoreLoadSitesMatchFullScan(t *testing.T) {
	for _, count := range []int{0, 1, 63, 64, 65, 130} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var b []byte
			targets := make([]uint64, 32)
			word := func(v uint32) { var x [4]byte; binary.LittleEndian.PutUint32(x[:], v); b = append(b, x[:]...) }
			word(nopWord)
			for i := 0; i < count; i++ {
				// A branch to some loads must keep the original load intact.
				if i%7 == 0 {
					word(0x14000002)
				} else {
					word(nopWord)
				}
				store := len(b)
				offset := uint32(i%32) << 10
				storeOp, loadOp := uint32(0xb90003e0), uint32(0xb94003e0)
				if i%2 != 0 {
					storeOp, loadOp = 0xf90003e0, 0xf94003e0
				}
				word(storeOp | offset | uint32(i%8))
				word(loadOp | offset | uint32((i+1)%8))
				if i%7 == 0 {
					branchTargetAdd(targets, store+4, 1<<20)
				}
			}
			a := &a64.Asm{B: bytes.Clone(b)}
			wantAsm := &a64.Asm{B: bytes.Clone(b)}
			f := fn{a: a, sc: &scratch{asm: a}, policy: currentCodegenPolicy()}
			reference := fn{a: wantAsm, sc: &scratch{asm: wantAsm}, policy: currentCodegenPolicy()}
			if !f.opt(optStoreLoadFwd) {
				t.Fatal("store-load forwarding disabled")
			}
			reference.forwardStoreLoads(wantAsm.B, len(wantAsm.B), targets)
			if err := f.finalizePeepholes(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(a.B, wantAsm.B) {
				t.Fatalf("%d sites: finalizer differed from full scan", count)
			}
		})
	}
}

// The candidate inventory must remain equivalent even when encodings almost
// match, including across its bounded-list fallback.
func TestStoreLoadSitesMixedEncodings(t *testing.T) {
	rng := rand.New(rand.NewSource(20261206))
	for trial := 0; trial < 200; trial++ {
		count := rng.Intn(180)
		var b []byte
		targets := make([]uint64, 64)
		word := func(v uint32) { var x [4]byte; binary.LittleEndian.PutUint32(x[:], v); b = append(b, x[:]...) }
		word(nopWord)
		for i := 0; i < count; i++ {
			target := rng.Intn(5) == 0
			if target {
				word(0x14000002)
			} else {
				word(nopWord)
			}
			store := len(b)
			offset := uint32(rng.Intn(64)) << 10
			st, ld := uint32(0xb90003e0), uint32(0xb94003e0)
			if rng.Intn(2) == 0 {
				st, ld = 0xf90003e0, 0xf94003e0
			}
			st |= offset | uint32(rng.Intn(31))
			ld |= offset | uint32(rng.Intn(32))
			switch rng.Intn(7) {
			case 0:
				ld ^= 1 << 10 // different frame slot
			case 1:
				ld ^= 1 << 30 // different access width
			case 2:
				st &^= 31 << 5 // non-SP base
			case 3:
				ld = nopWord
			}
			word(st)
			word(ld)
			if target {
				branchTargetAdd(targets, store+4, 1<<20)
			}
		}
		a := &a64.Asm{B: bytes.Clone(b)}
		referenceAsm := &a64.Asm{B: bytes.Clone(b)}
		f := fn{a: a, sc: &scratch{asm: a}, policy: currentCodegenPolicy()}
		reference := fn{a: referenceAsm, sc: &scratch{asm: referenceAsm}, policy: currentCodegenPolicy()}
		if !f.opt(optStoreLoadFwd) {
			t.Fatal("store-load forwarding disabled")
		}
		reference.forwardStoreLoads(referenceAsm.B, len(referenceAsm.B), targets)
		if err := f.finalizePeepholes(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a.B, referenceAsm.B) {
			t.Fatalf("trial %d: %d pairs differed from full scan", trial, count)
		}
	}
}
