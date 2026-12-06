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
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"testing"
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
