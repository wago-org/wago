// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && riscv64 && !tinygo && !wago_target_tinygo

package riscv64

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	native "github.com/wago-org/wago/src/core/runtime/riscv64"
)

func TestExpressionTapeAcrossFrameBarriersRV64(t *testing.T) {
	// Preserve the old value of local 0 across the write. The comparison
	// leaves an opaque value in the integer frame, so the final add also
	// consumes one operand that was already materialized.
	body := []byte{0x20, 0, 0x41, 3, 0x21, 0, 0x20, 0, 0x6a}
	// Right-heavy expression exceeds the tape's register depth.
	for i := 0; i < 7; i++ {
		body = append(body, 0x41, 1)
	}
	for i := 0; i < 7; i++ {
		body = append(body, 0x6a)
	}
	// Force a tape flush with live roots and then discard those values.
	for i := 0; i < 40; i++ {
		body = append(body, 0x41, 0)
	}
	for i := 0; i < 40; i++ {
		body = append(body, 0x1a)
	}
	body = append(body, 0x41, 0, 0x45, 0x6a, 0x0b)
	data := binaryModule(fixtureFunc{params: []byte{0x7f}, result: 0x7f, body: body})
	c, err := CompileWithOptions(data, CompileOptions{ForceFallback: true})
	if err != nil {
		t.Fatal(err)
	}
	i, err := c.Instantiate(native.MinNativeStackBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()

	module, err := wasm.DecodeModule(data)
	if err != nil {
		t.Fatal(err)
	}
	ft, _ := module.LocalFuncType(0)
	code, _, err := compileSWARPairsWithMemory(&module.Code[0], ft, nil, emissionMode{production: true})
	if err != nil {
		t.Fatal(err)
	}
	e, j, args, results, trap, _ := thunkFixtureRV64(t, 1)
	entry := thunkImageRV64(t, code)
	for _, input := range []uint32{0, 5, 100, ^uint32(0)} {
		want := uint64(input + 11)
		if got, err := i.Invoke(context.Background(), "a", uint64(input)); err != nil || got != want {
			t.Fatalf("integer(%d) = %d, %v, want %d", input, got, err, want)
		}
		binary.LittleEndian.PutUint64(args, uint64(input))
		if err := e.CallPrepared(entry, args, j.LinMemBase(), trap, results); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint64(results); got != want {
			t.Fatalf("SWAR(%d) = %d, want %d", input, got, want)
		}
	}
}
