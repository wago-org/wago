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
	"math/bits"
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
	checkExpressionTapeRV64(t, body, 0x7f, []uint64{0, 5, 100, 0xffffffff}, func(input uint64) uint64 {
		return uint64(uint32(input) + 11)
	})
}

func TestExpressionTapeLocalWriteSinksRV64(t *testing.T) {
	body := []byte{
		0x20, 0, // old input
		0x20, 0, 0x41, 5, 0x6a, 0x22, 0, // local.tee(input + 5)
		0x20, 0, 0x41, 2, 0x6a, 0x21, 0, // local.set(input + 7)
		0x6b,          // old input minus tee result
		0x20, 0, 0x6a, // add new local
		0x0b,
	}
	checkExpressionTapeRV64(t, body, 0x7f, []uint64{0, 5, 100, 0xffffffff}, func(input uint64) uint64 {
		return uint64(uint32(input) + 2)
	})
}

func TestExpressionTapeControlOperandsRV64(t *testing.T) {
	body := []byte{
		0x41, 35, // live prefix under the control frames
		0x02, 0x7f,
		0x41, 9, 0x20, 0, 0x41, 1, 0x71, 0x0d, 0, // branch with 9 if odd
		0x1a, 0x41, 6, 0x0b, 0x6a,
		0x20, 0, 0x45, 0x04, 0x7f, // add 3 if zero, 7 otherwise
		0x41, 3, 0x05, 0x41, 7, 0x0b, 0x6a,
		0x02, 0x7f, 0x02, 0x7f,
		0x41, 8, 0x20, 0, 0x41, 1, 0x71, 0x0e, 1, 0, 1, // choose the inner or outer label
		0x0b, 0x41, 2, 0x6a, 0x0b, 0x6a,
		0x0b,
	}
	checkExpressionTapeRV64(t, body, 0x7f, []uint64{0, 2, 5, 0xffffffff}, func(input uint64) uint64 {
		switch {
		case input == 0:
			return 54
		case input&1 == 0:
			return 58
		default:
			return 59
		}
	})
}

func TestExpressionTapeScalarMemoryOperandsRV64(t *testing.T) {
	fn := fixtureFunc{params: []byte{0x7f}, result: 0x7f, body: []byte{
		0x41, 19, // live across the bounds-checked store
		0x20, 0, 0x41, 1, 0x6a,
		0x20, 0, 0x41, 0xac, 2, 0x6a, // store input + 300
		0x3b, 0, 1,
		0x20, 0, 0x41, 1, 0x6a,
		0x2f, 0, 1,
		0x6a, 0x0b,
	}}
	compiled, err := CompileWithOptions(stateModule([]fixtureFunc{fn}, false, 1, 1, true, nil, nil), CompileOptions{ForceFallback: true})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := compiled.Instantiate(native.MinNativeStackBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	body, ft, memory := swarValidatedMemoryFunction(t, fn)
	code, _, err := compileSWARPairsWithMemory(body, ft, memory, emissionMode{production: true})
	if err != nil {
		t.Fatal(err)
	}
	engine, job, args, results, trap := swarScalarMemoryExecutionFixture(t)
	entry := thunkImageRV64(t, code)
	for _, input := range []uint64{0, 7, 65532} {
		want := uint64(uint16(input+300)) + 19
		if got, err := instance.Invoke(context.Background(), "a", input); err != nil || got != want {
			t.Fatalf("integer(%d) = %d, %v, want %d", input, got, err, want)
		}
		binary.LittleEndian.PutUint64(args, input)
		if err := engine.CallPrepared(entry, args, job.LinMemBase(), trap, results); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint64(results); got != want {
			t.Fatalf("SWAR(%d) = %d, want %d", input, got, want)
		}
	}
}

func TestExpressionTapeUnaryAndRotateRV64(t *testing.T) {
	t.Run("i32", func(t *testing.T) {
		body := []byte{
			0x20, 0, // input
			0x20, 0, 0x69, 0x41, 3, 0x77, 0x6a, // add rotl(popcnt(input), 3)
			0x20, 0, 0xad, 0x79, 0xa7, 0x6a, // add wrap(clz64(extend_u(input)))
			0x20, 0, 0xc0, 0x68, 0x6a, // add ctz(extend8_s(input))
			0x0b,
		}
		checkExpressionTapeRV64(t, body, 0x7f, []uint64{0, 8, 128, 0x80000000, 0xffffffff}, func(input uint64) uint64 {
			value := uint32(input)
			count := uint32(bits.RotateLeft32(uint32(bits.OnesCount32(value)), 3) +
				uint32(bits.LeadingZeros64(input)+bits.TrailingZeros32(uint32(int32(int8(value))))))
			return uint64(value + count)
		})
	})
	t.Run("i64", func(t *testing.T) {
		body := []byte{
			0x20, 0, // input
			0x20, 0, 0x42, 3, 0x8a, 0x7c, // add rotr(input, 3)
			0x20, 0, 0x50, 0xac, 0x7c, // add extend_s(eqz64(input))
			0x0b,
		}
		checkExpressionTapeRV64(t, body, 0x7e, []uint64{0, 1, 0x8000000000000000, ^uint64(0)}, func(input uint64) uint64 {
			if input == 0 {
				return 1
			}
			return input + bits.RotateLeft64(input, -3)
		})
	})
}

func checkExpressionTapeRV64(t *testing.T, body []byte, valueType byte, inputs []uint64, expected func(uint64) uint64) {
	t.Helper()
	data := binaryModule(fixtureFunc{params: []byte{valueType}, result: valueType, body: body})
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
	for _, input := range inputs {
		want := expected(input)
		if got, err := i.Invoke(context.Background(), "a", input); err != nil || got != want {
			t.Fatalf("integer(%d) = %d, %v, want %d", input, got, err, want)
		}
		binary.LittleEndian.PutUint64(args, input)
		if err := e.CallPrepared(entry, args, j.LinMemBase(), trap, results); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint64(results); got != want {
			t.Fatalf("SWAR(%d) = %d, want %d", input, got, want)
		}
	}
}
