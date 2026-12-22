// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago_test

import (
	"context"
	"strings"
	"testing"

	"github.com/wago-org/wago"
)

func uleb(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, uleb(uint64(len(payload)))...)
	return append(out, payload...)
}

// buildCustomPageSizeModule constructs a minimal Wasm binary with a single
// memory using custom-page-sizes encoding and exports:
//   - size() -> i32
//   - grow(delta: i32) -> i32
//   - load8(addr: i32) -> i32
//   - store8(addr: i32, val: i32)
func buildCustomPageSizeModule(flag byte, min, max uint64, hasMax bool, pageLog2 uint32, hasPageSize bool) []byte {
	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	// Type section:
	// 0: () -> (i32)
	// 1: (i32) -> (i32)
	// 2: (i32, i32) -> ()
	typeSec := []byte{
		3,
		0x60, 0, 1, 0x7f,
		0x60, 1, 0x7f, 1, 0x7f,
		0x60, 2, 0x7f, 0x7f, 0,
	}
	mod = append(mod, wasmSection(1, typeSec)...)

	// Function section: size(0), grow(1), load8(1), store8(2)
	mod = append(mod, wasmSection(3, []byte{4, 0, 1, 1, 2})...)

	// Memory section
	memPayload := []byte{1, flag}
	memPayload = append(memPayload, uleb(min)...)
	if hasMax {
		memPayload = append(memPayload, uleb(max)...)
	}
	if hasPageSize {
		memPayload = append(memPayload, uleb(uint64(pageLog2))...)
	}
	mod = append(mod, wasmSection(5, memPayload)...)

	// Export section: memory "mem", funcs "size", "grow", "load8", "store8"
	expSec := []byte{5}
	addExp := func(name string, kind byte, idx uint32) {
		expSec = append(expSec, uleb(uint64(len(name)))...)
		expSec = append(expSec, name...)
		expSec = append(expSec, kind)
		expSec = append(expSec, uleb(uint64(idx))...)
	}
	addExp("mem", 0x02, 0)
	addExp("size", 0x00, 0)
	addExp("grow", 0x00, 1)
	addExp("load8", 0x00, 2)
	addExp("store8", 0x00, 3)
	mod = append(mod, wasmSection(7, expSec)...)

	// Code section
	addBody := func(body []byte) []byte {
		b := append([]byte{0}, body...) // 0 local decls
		b = append(b, 0x0b)             // end
		return append(uleb(uint64(len(b))), b...)
	}
	codeSec := []byte{4}
	// size: memory.size 0
	codeSec = append(codeSec, addBody([]byte{0x3f, 0x00})...)
	// grow: local.get 0; memory.grow 0
	codeSec = append(codeSec, addBody([]byte{0x20, 0x00, 0x40, 0x00})...)
	// load8: local.get 0; i32.load8_u align=0 offset=0
	codeSec = append(codeSec, addBody([]byte{0x20, 0x00, 0x2d, 0x00, 0x00})...)
	// store8: local.get 0; local.get 1; i32.store8 align=0 offset=0
	codeSec = append(codeSec, addBody([]byte{0x20, 0x00, 0x20, 0x01, 0x3a, 0x00, 0x00})...)
	mod = append(mod, wasmSection(10, codeSec)...)
	return mod
}

func TestCustomPageSizesDefaultEnabledAndValidation(t *testing.T) {
	cfg := wago.NewRuntimeConfig()
	if !cfg.CoreFeatures().IsEnabled(wago.CoreFeatureCustomPageSizes) {
		t.Fatal("CoreFeatureCustomPageSizes must be enabled by default")
	}

	// Valid 1-byte page memory: flag = 0x09 (hasMax=1 | customPageSize=8), min=8, max=32, log2=0.
	valid1B := buildCustomPageSizeModule(0x09, 8, 32, true, 0, true)
	if _, err := cfg.Compile(valid1B); err != nil {
		t.Fatalf("compile valid 1-byte page module: %v", err)
	}

	// Valid explicit 64 KiB page memory: flag = 0x09, min=1, max=2, log2=16.
	valid64K := buildCustomPageSizeModule(0x09, 1, 2, true, 16, true)
	if _, err := cfg.Compile(valid64K); err != nil {
		t.Fatalf("compile valid 64KiB custom page module: %v", err)
	}

	// Valid 1-byte page memory with max > 65536 (allowed because 2^(32-0) > 100000).
	validLarge1B := buildCustomPageSizeModule(0x09, 16, 100000, true, 0, true)
	if _, err := cfg.Compile(validLarge1B); err != nil {
		t.Fatalf("compile valid 100000-byte 1-byte-page module: %v", err)
	}

	// Disabled feature flag must reject custom-page-sizes.
	disabledCfg := cfg.WithFeature(wago.CoreFeatureCustomPageSizes, false)
	if _, err := disabledCfg.Compile(valid1B); err == nil {
		t.Fatal("expected error when CoreFeatureCustomPageSizes is disabled")
	}

	// Invalid page_size_log2 values must fail validation.
	for _, badLog2 := range []uint32{1, 4, 8, 12, 15, 17, 20, 32} {
		bad := buildCustomPageSizeModule(0x09, 1, 2, true, badLog2, true)
		if _, err := cfg.Compile(bad); err == nil {
			t.Fatalf("expected validation error for invalid page_size_log2=%d", badLog2)
		}
	}

	// Invalid 64 KiB page memory with max > 65536.
	bad64KMax := buildCustomPageSizeModule(0x09, 1, 65537, true, 16, true)
	if _, err := cfg.Compile(bad64KMax); err == nil {
		t.Fatal("expected validation error for 64 KiB memory with max=65537")
	}

	// Invalid max < min.
	badOrder := buildCustomPageSizeModule(0x09, 16, 8, true, 0, true)
	if _, err := cfg.Compile(badOrder); err == nil {
		t.Fatal("expected validation error for max < min")
	}

	// Invalid shared without max (flag = 0x0a = shared|customPageSize, no hasMax).
	badShared := buildCustomPageSizeModule(0x0a, 16, 0, false, 0, true)
	if _, err := cfg.Compile(badShared); err == nil {
		t.Fatal("expected error for shared custom-page-size memory without max")
	}
}

func TestCustomPageSizes1ByteExecutionAndExactBounds(t *testing.T) {
	// Test both default config (signals-based on arm64/linux-amd64) and explicit bounds.
	for _, mode := range []wago.BoundsCheckMode{wago.BoundsChecksExplicit, wago.BoundsChecksSignalsBased} {
		if mode == wago.BoundsChecksSignalsBased && !wago.GuardPageSupported() {
			continue
		}
		t.Run(mode.String(), func(t *testing.T) {
			cfg := wago.NewRuntimeConfig().WithBoundsChecks(mode)
			rt := wago.NewRuntime(wago.WithRuntimeConfig(cfg))
			defer rt.Close()

			// (memory (pagesize 1) 8 32)
			wasmBytes := buildCustomPageSizeModule(0x09, 8, 32, true, 0, true)
			mod, err := rt.Compile(wasmBytes)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			inst, err := rt.Instantiate(context.Background(), mod)
			if err != nil {
				t.Fatalf("Instantiate: %v", err)
			}
			defer inst.Close()

			// memory.size == 8 (bytes)
			res, err := inst.Invoke("size")
			if err != nil || len(res) != 1 || res[0] != 8 {
				t.Fatalf("size() = %v, %v; want 8", res, err)
			}

			// Store & load at byte 7 (last valid byte).
			if _, err := inst.Invoke("store8", 7, 0xab); err != nil {
				t.Fatalf("store8(7) failed: %v", err)
			}
			res, err = inst.Invoke("load8", 7)
			if err != nil || res[0] != 0xab {
				t.Fatalf("load8(7) = %v, %v; want 0xab", res, err)
			}

			// Byte 8 MUST trap out-of-bounds even on 16 KiB OS pages!
			if _, err := inst.Invoke("load8", 8); err == nil {
				t.Fatal("load8(8) unexpectedly succeeded; expected out-of-bounds trap")
			}

			// Grow by 8 -> old size 8, new size 16.
			res, err = inst.Invoke("grow", 8)
			if err != nil || uint32(res[0]) != 8 {
				t.Fatalf("grow(8) = %v, %v; want 8", res, err)
			}
			res, err = inst.Invoke("size")
			if err != nil || res[0] != 16 {
				t.Fatalf("size() after grow(8) = %v, %v; want 16", res, err)
			}

			// Byte 15 now in bounds; byte 16 must trap.
			if _, err := inst.Invoke("store8", 15, 0xcd); err != nil {
				t.Fatalf("store8(15) failed: %v", err)
			}
			res, err = inst.Invoke("load8", 15)
			if err != nil || res[0] != 0xcd {
				t.Fatalf("load8(15) = %v, %v; want 0xcd", res, err)
			}
			if _, err := inst.Invoke("load8", 16); err == nil {
				t.Fatal("load8(16) unexpectedly succeeded; expected out-of-bounds trap")
			}

			// Grow by 17 exceeds max 32 -> must return -1 (0xffffffff) and keep size 16.
			res, err = inst.Invoke("grow", 17)
			if err != nil || uint32(res[0]) != 0xffffffff {
				t.Fatalf("grow(17) = %x, %v; want 0xffffffff", uint32(res[0]), err)
			}
			res, err = inst.Invoke("size")
			if err != nil || res[0] != 16 {
				t.Fatalf("size() after failed grow = %v, %v; want 16", res, err)
			}

			// Grow by 16 reaches exact max 32.
			res, err = inst.Invoke("grow", 16)
			if err != nil || uint32(res[0]) != 16 {
				t.Fatalf("grow(16) = %v, %v; want 16", res, err)
			}
			res, err = inst.Invoke("size")
			if err != nil || res[0] != 32 {
				t.Fatalf("size() after grow(16) = %v, %v; want 32", res, err)
			}
			mem := inst.Memory()
			if mem == nil {
				t.Fatal("missing exported memory")
			}
			if mem.PageSize() != 1 {
				t.Fatalf("mem.PageSize() = %d, want 1", mem.PageSize())
			}
			if got := len(mem.UnsafeBytes()); got != 32 {
				t.Fatalf("len(mem.UnsafeBytes()) = %d, want 32", got)
			}
		})
	}
}

func TestCustomPageSizesHostImportAndMismatch(t *testing.T) {
	// Module importing (import "env" "m" (memory (pagesize 1) 16 64))
	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, []byte{1, 0x60, 0, 1, 0x7f})...) // () -> i32
	// Import section: "env" "m" mem (flag=0x09, min=16, max=64, log2=0)
	imp := []byte{1, 3, 'e', 'n', 'v', 1, 'm', 0x02, 0x09}
	imp = append(imp, uleb(16)...)
	imp = append(imp, uleb(64)...)
	imp = append(imp, uleb(0)...)
	mod = append(mod, wasmSection(2, imp)...)
	mod = append(mod, wasmSection(3, []byte{1, 0})...)
	mod = append(mod, wasmSection(7, []byte{1, 4, 's', 'i', 'z', 'e', 0x00, 0})...)
	mod = append(mod, wasmSection(10, []byte{1, 4, 0, 0x3f, 0x00, 0x0b})...)

	rt := wago.NewRuntime()
	defer rt.Close()

	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Importing a standard 64 KiB memory MUST fail with page size mismatch.
	mem64K, err := wago.NewMemory(1, 2)
	if err != nil {
		t.Fatalf("NewMemory: %v", err)
	}
	defer mem64K.Close()
	if _, err := rt.Instantiate(context.Background(), compiled, wago.WithImports(wago.NewImports().Memory("env", "m", mem64K))); err == nil || !strings.Contains(err.Error(), "page size mismatch") {
		t.Fatalf("expected page size mismatch error, got %v", err)
	}

	// Importing a 1-byte page memory MUST succeed!
	mem1B, err := wago.NewMemoryWithPageSize(16, 64, 1)
	if err != nil {
		t.Fatalf("NewMemoryWithPageSize: %v", err)
	}
	defer mem1B.Close()
	if mem1B.PageSize() != 1 {
		t.Fatalf("mem1B.PageSize() = %d, want 1", mem1B.PageSize())
	}
	inst, err := rt.Instantiate(context.Background(), compiled, wago.WithImports(wago.NewImports().Memory("env", "m", mem1B)))
	if err != nil {
		t.Fatalf("Instantiate with 1B memory: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("size")
	if err != nil || res[0] != 16 {
		t.Fatalf("size() = %v, %v; want 16", res, err)
	}
}

func BenchmarkCustomPageSize1ByteInstantiateAndGrow(b *testing.B) {
	rt := wago.NewRuntime()
	defer rt.Close()
	mod, err := rt.Compile(buildCustomPageSizeModule(0x09, 64, 4096, true, 0, true))
	if err != nil {
		b.Fatalf("Compile: %v", err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		inst, err := rt.Instantiate(ctx, mod)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := inst.Invoke("grow", 256); err != nil {
			b.Fatal(err)
		}
		_ = inst.Close()
	}
}
