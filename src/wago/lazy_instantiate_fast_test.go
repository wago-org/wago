// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"sync"
	"testing"
)

func buildFastLazyTestSection(id byte, payload []byte) []byte {
	out := []byte{id}
	n := uint32(len(payload))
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
	return append(out, payload...)
}

func buildFastLazyTestModule(sections ...[]byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

func buildFastLazyTestCode(bodies ...[]byte) []byte {
	out := []byte{byte(len(bodies))}
	for _, b := range bodies {
		out = append(out, byte(len(b)+1), 0)
		out = append(out, b...)
	}
	return buildFastLazyTestSection(10, out)
}

func TestFastLazyInfallibleStartAndEagerTrappingStart(t *testing.T) {
	// 1. Infallible start: writes (memory.size << 16) to offset 0x100 within 1 initial page (65536B)
	// and updates global 0 to 42. Must run before first ReadUint32Le, Global, or Invoke.
	infallibleWasm := buildFastLazyTestModule(
		buildFastLazyTestSection(1, []byte{
			2,
			0x60, 0, 0, // type 0: () -> ()
			0x60, 0, 1, 0x7f, // type 1: () -> i32
		}),
		buildFastLazyTestSection(3, []byte{2, 0, 1}),
		buildFastLazyTestSection(5, []byte{1, 0x00, 1}),                      // memory min=1 page
		buildFastLazyTestSection(6, []byte{1, 0x7f, 0x01, 0x41, 0x00, 0x0b}), // mutable i32 global 0 = 0
		buildFastLazyTestSection(7, []byte{
			2,
			4, 'r', 'e', 'a', 'd', 0x00, 1,
			1, 'g', 0x03, 0,
		}),
		buildFastLazyTestSection(8, []byte{0}), // start = func 0
		buildFastLazyTestCode(
			// func 0 (start): mem[0x100] = memory.size << 16; global 0 = 42
			[]byte{
				0x41, 0x80, 0x02, // i32.const 256
				0x3f, 0x00, // memory.size 0
				0x41, 0x10, 0x74, // i32.const 16; i32.shl
				0x36, 0x02, 0x00, // i32.store
				0x41, 42, 0x24, 0x00, // i32.const 42; global.set 0
				0x0b,
			},
			// func 1 (read): return i32.load(256) + global.get 0
			[]byte{
				0x41, 0x80, 0x02, 0x28, 0x02, 0x00,
				0x23, 0x00,
				0x6a, 0x0b,
			},
		),
	)

	compiled, err := Compile(infallibleWasm)
	if err != nil {
		t.Fatalf("Compile infallible start failed: %v", err)
	}
	defer compiled.Close()
	if !compiled.startInfallible {
		t.Fatalf("expected startInfallible=true for pure constant-bounded start")
	}

	// Verify memory read observes start side effects before any Invoke.
	instMem, err := Instantiate(compiled)
	if err != nil {
		t.Fatalf("Instantiate(infallible start) failed: %v", err)
	}
	gotMem, ok := instMem.ReadUint32Le(256)
	if !ok || gotMem != 65536 {
		t.Fatalf("ReadUint32Le(256) = (%d, %v), want (65536, true)", gotMem, ok)
	}
	gotGlob, err := instMem.Global("g")
	if err != nil || gotGlob != 42 {
		t.Fatalf("Global(g) = (%d, %v), want (42, nil)", gotGlob, err)
	}
	_ = instMem.Close()

	// Verify concurrent multi-instantiation (1st claims preallocLazy, rest allocate fresh)
	// and Invoke observes start side effects.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in, err := Instantiate(compiled)
			if err != nil {
				t.Errorf("concurrent Instantiate failed: %v", err)
				return
			}
			defer in.Close()
			res, err := in.Invoke("read")
			if err != nil || len(res) != 1 || res[0] != 65536+42 {
				t.Errorf("Invoke(read) = (%v, %v), want ([%d], nil)", res, err, 65536+42)
			}
		}()
	}
	wg.Wait()

	// 2. Trapping start (OOB store at 65536 in 1-page memory): MUST trap eagerly at Instantiate time!
	trappingWasm := buildFastLazyTestModule(
		buildFastLazyTestSection(1, []byte{1, 0x60, 0, 0}),
		buildFastLazyTestSection(3, []byte{1, 0}),
		buildFastLazyTestSection(5, []byte{1, 0x00, 1}),
		buildFastLazyTestSection(8, []byte{0}),
		buildFastLazyTestCode([]byte{
			0x41, 0x80, 0x80, 0x04, // i32.const 65536 (OOB!)
			0x41, 0x01,
			0x36, 0x02, 0x00, // i32.store
			0x0b,
		}),
	)
	trapCompiled, err := Compile(trappingWasm)
	if err != nil {
		t.Fatalf("Compile trapping start failed: %v", err)
	}
	defer trapCompiled.Close()
	if trapCompiled.startInfallible {
		t.Fatalf("OOB start must NOT be marked startInfallible")
	}
	if inst, err := Instantiate(trapCompiled); err == nil {
		_ = inst.Close()
		t.Fatalf("expected eager trap at Instantiate time for OOB start")
	}

	// 3. Closed compiled module must fail cleanly even on fast Instantiate path.
	closedCompiled, err := Compile(infallibleWasm)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	_ = closedCompiled.Close()
	if inst, err := Instantiate(closedCompiled); err == nil {
		_ = inst.Close()
		t.Fatalf("expected error instantiating closed *Compiled")
	}
}

func TestFastLazyTableIndirectAndOOBElem(t *testing.T) {
	// Module with funcref table + active elem + call_indirect.
	tableWasm := buildFastLazyTestModule(
		buildFastLazyTestSection(1, []byte{1, 0x60, 1, 0x7f, 1, 0x7f}), // (i32) -> i32
		buildFastLazyTestSection(3, []byte{2, 0, 0}),
		buildFastLazyTestSection(4, []byte{1, 0x70, 0x00, 2}), // funcref table min=2
		buildFastLazyTestSection(7, []byte{1, 4, 'c', 'a', 'l', 'l', 0x00, 1}),
		buildFastLazyTestSection(9, []byte{1, 0x00, 0x41, 0x01, 0x0b, 1, 0}), // elem at offset 1: func 0
		buildFastLazyTestCode(
			// func 0: x + 7
			[]byte{0x20, 0, 0x41, 7, 0x6a, 0x0b},
			// func 1: call_indirect(x, tableIdx=1)
			[]byte{0x20, 0, 0x41, 1, 0x11, 0, 0, 0x0b},
		),
	)
	compiled, err := Compile(tableWasm)
	if err != nil {
		t.Fatalf("Compile table module failed: %v", err)
	}
	defer compiled.Close()
	inst, err := Instantiate(compiled)
	if err != nil {
		t.Fatalf("Instantiate table module failed: %v", err)
	}
	defer inst.Close()
	res, err := inst.Invoke("call", 35)
	if err != nil || len(res) != 1 || res[0] != 42 {
		t.Fatalf("Invoke(call, 35) = (%v, %v), want ([42], nil)", res, err)
	}

	// Active elem out of bounds MUST fail eagerly at Instantiate time!
	oobElemWasm := buildFastLazyTestModule(
		buildFastLazyTestSection(1, []byte{1, 0x60, 0, 0}),
		buildFastLazyTestSection(3, []byte{1, 0}),
		buildFastLazyTestSection(4, []byte{1, 0x70, 0x00, 1}),                // table size 1
		buildFastLazyTestSection(9, []byte{1, 0x00, 0x41, 0x05, 0x0b, 1, 0}), // offset 5 > 1 (OOB!)
		buildFastLazyTestCode([]byte{0x0b}),
	)
	oobCompiled, err := Compile(oobElemWasm)
	if err != nil {
		t.Fatalf("Compile OOB elem failed: %v", err)
	}
	defer oobCompiled.Close()
	if bad, err := Instantiate(oobCompiled); err == nil {
		_ = bad.Close()
		t.Fatalf("expected eager Instantiate error for OOB active element segment")
	}
}
