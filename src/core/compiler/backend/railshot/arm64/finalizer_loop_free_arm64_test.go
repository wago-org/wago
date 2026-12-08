// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && darwin

package arm64

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"

	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
)

// These instruction streams have forward edges and no loop-only patterns.
// Marking one as loop-bearing selects the general finalizer scan without
// making its extra loop recipes applicable.
func TestLoopFreeFinalizerMatchesGeneralScan(t *testing.T) {
	rng := rand.New(rand.NewSource(20261206))
	words := [...]uint32{
		nopWord, 0x14000002, 0x54000040, // forward branches
		0x91000400, 0xd2800020, // add and constant
		0xb90003e0, 0xb94003e1, // adjacent stack store/load candidates
		0xf90003e2, 0xf94003e3,
	}
	for trial := 0; trial < 200; trial++ {
		code := make([]byte, 4*(2+rng.Intn(512)))
		for i := 0; i < len(code); i += 4 {
			binary.LittleEndian.PutUint32(code[i:], words[rng.Intn(len(words))])
		}
		fastAsm := &a64.Asm{B: bytes.Clone(code)}
		generalAsm := &a64.Asm{B: bytes.Clone(code)}
		fast := fn{a: fastAsm, sc: &scratch{asm: fastAsm}, policy: currentCodegenPolicy()}
		general := fn{a: generalAsm, sc: &scratch{asm: generalAsm}, policy: currentCodegenPolicy(), hasLoop: true}
		if err := fast.finalizePeepholes(); err != nil {
			t.Fatalf("trial %d fast scan: %v", trial, err)
		}
		if err := general.finalizePeepholes(); err != nil {
			t.Fatalf("trial %d general scan: %v", trial, err)
		}
		if !bytes.Equal(fastAsm.B, generalAsm.B) {
			t.Fatalf("trial %d: loop-free and general scans produced different code", trial)
		}
	}
}
