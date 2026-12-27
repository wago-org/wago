// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !tinygo

package wago_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	wago "github.com/wago-org/wago/src/wago"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func simdEncodeRawBody(body []byte) []byte {
	return append(wasmtest.ULEB(uint32(len(body))), body...)
}

func simdEmitF64Const(b *bytes.Buffer, v float64) {
	b.WriteByte(0x44)
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], math.Float64bits(v))
	b.Write(buf[:])
}

func simdEmitI32Const(b *bytes.Buffer, v int32) {
	b.WriteByte(0x41)
	b.Write(wasmtest.SLEB32(v))
}

func simdEmitMemOp(b *bytes.Buffer, op byte, align, offset uint32) {
	b.WriteByte(op)
	b.Write(wasmtest.ULEB(align))
	b.Write(wasmtest.ULEB(offset))
}

func simdBuildMemFuncModule(params []byte, localRuns [][2]uint32, body []byte) []byte {
	var typeEntry bytes.Buffer
	typeEntry.WriteByte(0x60)
	typeEntry.Write(wasmtest.ULEB(uint32(len(params))))
	typeEntry.Write(params)
	typeEntry.WriteByte(0) // void result

	var code bytes.Buffer
	code.Write(wasmtest.ULEB(uint32(len(localRuns))))
	for _, r := range localRuns {
		code.Write(wasmtest.ULEB(r[0]))
		code.WriteByte(byte(r[1]))
	}
	code.Write(body)
	code.WriteByte(0x0b)

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(typeEntry.Bytes())),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(5, wasmtest.Vec([]byte{0x00, 0x02})), // 2 pages = 128 KiB
		wasmtest.Section(7, wasmtest.Vec(
			wasmtest.ExportEntry("mem", 2, 0),
			wasmtest.ExportEntry("run", 0, 0),
		)),
		wasmtest.Section(10, wasmtest.Vec(simdEncodeRawBody(code.Bytes()))),
	)
}

func TestSIMDArrayPreLoopSoundnessRegressions(t *testing.T) {
	// 1. Negative i32.add offset (j - 8) in 3-tap f64 stencil must not drop bits 24..31.
	t.Run("NegativeAddOffsetStencil", func(t *testing.T) {
		// params: (dstBase i32, srcBase i32, limit i32), local 3: j (i32)
		// for j = 8; j <u limit; j += 8:
		//   dst[j] = 0.25 * (src[j-8] + src[j] + src[j+8])
		var b bytes.Buffer
		simdEmitI32Const(&b, 8)
		b.Write([]byte{0x21, 3}) // local.set 3 (j = 8)
		b.Write([]byte{0x03, 0x40})
		// addr = dstBase + j
		b.Write([]byte{0x20, 0, 0x20, 3, 0x6a})
		// src[j + (-8)]
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		simdEmitI32Const(&b, -8)
		b.WriteByte(0x6a)
		simdEmitMemOp(&b, 0x2b, 3, 0) // f64.load
		// + src[j]
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.WriteByte(0xa0) // f64.add
		// + src[j + 8]
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.WriteByte(0xa0)
		simdEmitF64Const(&b, 0.25)
		b.WriteByte(0xa2) // f64.mul
		simdEmitMemOp(&b, 0x39, 3, 0)
		// j += 8; br_if 0 (j <u limit)
		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		b.Write([]byte{0x22, 3, 0x20, 2, 0x49, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, [][2]uint32{{1, 0x7f}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		const n = 32
		const srcBase, dstBase = 0, 1024
		for i := 0; i < n+2; i++ {
			binary.LittleEndian.PutUint64(mem[srcBase+i*8:], math.Float64bits(float64(i+1)*1.5))
		}
		if _, err := inst.Invoke("run", wago.I32(dstBase), wago.I32(srcBase), wago.I32(int32(n*8))); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 1; i < n; i++ {
			got := math.Float64frombits(binary.LittleEndian.Uint64(mem[dstBase+i*8:]))
			a := float64(i) * 1.5
			c := float64(i+1) * 1.5
			d := float64(i+2) * 1.5
			want := ((a + c) + d) * 0.25
			if math.Float64bits(got) != math.Float64bits(want) {
				t.Fatalf("idx %d: got %v, want %v", i, got, want)
			}
		}
	})

	// 2. Bottom-tested irI32LtU loop entered with j >=u limit must execute exactly 1 scalar iteration.
	t.Run("UnsignedLtUEntryAboveLimit", func(t *testing.T) {
		// params: (j i32, limit i32, srcBase i32)
		// do { mem[j] = mem[j] + 2.0 * mem[srcBase + j]; j += 8; } while (j <u limit)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 0}) // dst addr = j
		b.Write([]byte{0x20, 0})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		simdEmitF64Const(&b, 2.0)
		b.Write([]byte{0x20, 2, 0x20, 0, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.WriteByte(0xa2)
		b.WriteByte(0xa0)
		simdEmitMemOp(&b, 0x39, 3, 0)
		b.Write([]byte{0x20, 0})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		b.Write([]byte{0x22, 0, 0x20, 1, 0x49, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, nil, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		for i := 0; i < 16; i++ {
			binary.LittleEndian.PutUint64(mem[i*8:], math.Float64bits(10.0))
			binary.LittleEndian.PutUint64(mem[256+i*8:], math.Float64bits(3.0))
		}
		// Enter with j=64 >= limit=16: must modify ONLY mem[64..72), not mem[72..]!
		if _, err := inst.Invoke("run", wago.I32(64), wago.I32(16), wago.I32(256)); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		if got := math.Float64frombits(binary.LittleEndian.Uint64(mem[64:])); got != 16.0 {
			t.Fatalf("mem[64] = %v, want 16.0", got)
		}
		if got := math.Float64frombits(binary.LittleEndian.Uint64(mem[72:])); got != 10.0 {
			t.Fatalf("mem[72] = %v, want 10.0 (underflow corrupted extra elements!)", got)
		}
	})

	// 3. AXPY scale-load aliasing when dstStart == 0 must not underflow dstStart - 8.
	t.Run("AliasingAtOffsetZero", func(t *testing.T) {
		// params: (dstBase i32, srcBase i32, scaleAddr i32, limit i32), local 4: j
		// do { dst[j] = dst[j] + mem[scaleAddr] * src[j]; j += 8; } while (j <u limit)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 0, 0x20, 4, 0x6a})
		b.Write([]byte{0x20, 0, 0x20, 4, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.Write([]byte{0x20, 2})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.Write([]byte{0x20, 1, 0x20, 4, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		b.WriteByte(0xa2)
		b.WriteByte(0xa0)
		simdEmitMemOp(&b, 0x39, 3, 0)
		b.Write([]byte{0x20, 4})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		b.Write([]byte{0x22, 4, 0x20, 3, 0x49, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f, 0x7f}, [][2]uint32{{1, 0x7f}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		const n = 16
		const srcBase = 512
		refDst := make([]float64, n)
		refSrc := make([]float64, n)
		for i := 0; i < n; i++ {
			refDst[i] = float64(i + 2)
			refSrc[i] = float64(i + 1)
			binary.LittleEndian.PutUint64(mem[i*8:], math.Float64bits(refDst[i]))
			binary.LittleEndian.PutUint64(mem[srcBase+i*8:], math.Float64bits(refSrc[i]))
		}
		// Run with dstBase=0, scaleAddr=0: iteration 0 updates dst[0], which changes scale for iterations 1..n-1!
		if _, err := inst.Invoke("run", wago.I32(0), wago.I32(srcBase), wago.I32(0), wago.I32(int32(n*8))); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 0; i < n; i++ {
			refDst[i] = refDst[i] + refDst[0]*refSrc[i]
		}
		for i := 0; i < n; i++ {
			got := math.Float64frombits(binary.LittleEndian.Uint64(mem[i*8:]))
			if math.Float64bits(got) != math.Float64bits(refDst[i]) {
				t.Fatalf("idx %d: got %v, want %v (dstStart<8 aliasing underflow!)", i, got, refDst[i])
			}
		}
	})

	// 4. Non-commutative f64.sub DAG where rhs dies while lhs stays live must not clobber rhs register.
	t.Run("NonCommutativeSubDAG", func(t *testing.T) {
		// params: (dstBase i32, srcBase i32, limit i32), local 3: j, local 4: t (f64)
		// do {
		//   t = src[j] * 3.0;
		//   dst[j] = (t - (src[j+8] + 1.0)) + t;
		//   j += 8;
		// } while (j <u limit)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 0)
		simdEmitF64Const(&b, 3.0)
		b.WriteByte(0xa2)
		b.Write([]byte{0x21, 4}) // t = src[j] * 3.0

		b.Write([]byte{0x20, 0, 0x20, 3, 0x6a}) // dst addr
		b.Write([]byte{0x20, 4})                // t (still has 1 more use!)
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		simdEmitMemOp(&b, 0x2b, 3, 8) // src[j+8]
		simdEmitF64Const(&b, 1.0)
		b.WriteByte(0xa0)        // rhs = src[j+8] + 1.0 (dies here!)
		b.WriteByte(0xa1)        // t - rhs
		b.Write([]byte{0x20, 4}) // + t
		b.WriteByte(0xa0)
		simdEmitMemOp(&b, 0x39, 3, 0)

		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		b.Write([]byte{0x22, 3, 0x20, 2, 0x49, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, [][2]uint32{{1, 0x7f}, {1, 0x7c}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		const n = 24
		const dstBase, srcBase = 0, 1024
		for i := 0; i < n+2; i++ {
			binary.LittleEndian.PutUint64(mem[srcBase+i*8:], math.Float64bits(float64(i+2)))
		}
		if _, err := inst.Invoke("run", wago.I32(dstBase), wago.I32(srcBase), wago.I32(int32(n*8))); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 0; i < n; i++ {
			got := math.Float64frombits(binary.LittleEndian.Uint64(mem[dstBase+i*8:]))
			tv := float64(i+2) * 3.0
			rhs := float64(i+3) + 1.0
			want := (tv - rhs) + tv
			if math.Float64bits(got) != math.Float64bits(want) {
				t.Fatalf("idx %d: got %v, want %v", i, got, want)
			}
		}
	})

	// 5. 33-bit Wasm memarg.offset overflow near 0xFFFFFFF0 must trap OOB instead of wrapping to 0.
	t.Run("MemargOffset33BitOOB", func(t *testing.T) {
		// params: (j i32, limit i32)
		// do { mem[j + offset=16] = mem[j + offset=16] + 1.0; j += 8; } while (j != limit)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 0})
		b.Write([]byte{0x20, 0})
		simdEmitMemOp(&b, 0x2b, 3, 16)
		simdEmitF64Const(&b, 1.0)
		b.WriteByte(0xa0)
		simdEmitMemOp(&b, 0x39, 3, 16)
		b.Write([]byte{0x20, 0})
		simdEmitI32Const(&b, 8)
		b.WriteByte(0x6a)
		b.Write([]byte{0x22, 0, 0x20, 1, 0x47, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f}, nil, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		// j = 0xFFFFFFF0, limit = 0x100: EA = 0xFFFFFFF0 + 16 = 0x1_0000_0000 MUST trap OOB!
		if _, err := inst.Invoke("run", wago.I32(-16), wago.I32(256)); err == nil {
			t.Fatal("expected out-of-bounds trap for 33-bit EA 0x100000000, got nil")
		}
	})

	// 6. 8-byte pointer wildcopy near 32B chunk boundary (diff in 33..39 must not compute vCnt=0 and wrap).
	t.Run("Wildcopy8ByteNearChunkBoundary", func(t *testing.T) {
		// params: (src i32, dst i32, lim i32)
		// do { i64.store(dst, i64.load(src)); src += 8; dst += 8; } while (dst <u lim)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 1, 0x20, 0})
		simdEmitMemOp(&b, 0x29, 3, 0) // i64.load
		simdEmitMemOp(&b, 0x37, 3, 0) // i64.store
		b.Write([]byte{0x20, 0})
		simdEmitI32Const(&b, 8)
		b.Write([]byte{0x6a, 0x21, 0}) // src += 8
		b.Write([]byte{0x20, 1})
		simdEmitI32Const(&b, 8)
		b.Write([]byte{0x6a, 0x22, 1, 0x20, 2, 0x49, 0x0d, 0x00}) // dst += 8; br_if (dst <u lim)
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, nil, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		const srcBase, dstBase = 64, 512
		for i := 0; i < 128; i++ {
			mem[srcBase+i] = byte(i*7 + 3)
		}
		for diff := 1; diff <= 80; diff++ {
			for i := 0; i < 128; i++ {
				mem[dstBase+i] = 0xAA
			}
			if _, err := inst.Invoke("run", wago.I32(srcBase), wago.I32(dstBase), wago.I32(int32(dstBase+diff))); err != nil {
				t.Fatalf("diff=%d: invoke trapped: %v", diff, err)
			}
			copied := ((diff + 7) / 8) * 8
			for i := 0; i < copied; i++ {
				if mem[dstBase+i] != mem[srcBase+i] {
					t.Fatalf("diff=%d byte %d: got %02x, want %02x", diff, i, mem[dstBase+i], mem[srcBase+i])
				}
			}
			if mem[dstBase+copied] != 0xAA {
				t.Fatalf("diff=%d overwrote sentinel at %d: got %02x", diff, copied, mem[dstBase+copied])
			}
		}
	})

	// 7. Forward byte-by-byte copy with small overlap (0 < dst-src < 32) must repeat written bytes (RLE),
	// including for 17..32 byte counts handled by the 16..31B small-copy path.
	t.Run("ForwardByteCopySmallOverlapRLE", func(t *testing.T) {
		// params: (src i32, dst i32, n i32), local 3: i
		// do { i32.store8(dst+i, i32.load8_u(src+i)); i += 1; } while (i != n)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
		b.Write([]byte{0x20, 0, 0x20, 3, 0x6a})
		simdEmitMemOp(&b, 0x2d, 0, 0) // i32.load8_u
		simdEmitMemOp(&b, 0x3a, 0, 0) // i32.store8
		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 1)
		b.Write([]byte{0x6a, 0x22, 3, 0x20, 2, 0x47, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, [][2]uint32{{1, 0x7f}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		for _, dist := range []int{1, 2, 3, 4, 7, 15, 16, 20} {
			for _, n := range []int{17, 20, 24, 31, 32, 33, 48} {
				const base = 1024
				ref := make([]byte, dist+n+8)
				for i := range ref {
					ref[i] = byte(0x20 + i)
					mem[base+i] = ref[i]
				}
				for i := 0; i < n; i++ {
					ref[dist+i] = ref[i]
				}
				if _, err := inst.Invoke("run", wago.I32(base), wago.I32(int32(base+dist)), wago.I32(int32(n))); err != nil {
					t.Fatalf("dist=%d n=%d: invoke: %v", dist, n, err)
				}
				for i := 0; i < dist+n; i++ {
					if mem[base+i] != ref[i] {
						t.Fatalf("dist=%d n=%d byte %d: got %02x, want %02x", dist, n, i, mem[base+i], ref[i])
					}
				}
			}
		}
	})

	// 8. Multi-store map loop with aliased equal destination pointers (p0 == p1) must apply both updates.
	t.Run("MultiStoreAliasedEqualDst", func(t *testing.T) {
		// params: (p0 i32, p1 i32, cnt i32)
		// do {
		//   mem[p0] = mem[p0] + 1;
		//   mem[p1] = mem[p1] + 1;
		//   p0 += 1; p1 += 1; cnt -= 1;
		// } while (cnt != 0)
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40})
		b.Write([]byte{0x20, 0, 0x20, 0})
		simdEmitMemOp(&b, 0x2d, 0, 0)
		simdEmitI32Const(&b, 1)
		b.WriteByte(0x6a)
		simdEmitMemOp(&b, 0x3a, 0, 0)
		b.Write([]byte{0x20, 1, 0x20, 1})
		simdEmitMemOp(&b, 0x2d, 0, 0)
		simdEmitI32Const(&b, 1)
		b.WriteByte(0x6a)
		simdEmitMemOp(&b, 0x3a, 0, 0)
		b.Write([]byte{0x20, 0})
		simdEmitI32Const(&b, 1)
		b.Write([]byte{0x6a, 0x21, 0})
		b.Write([]byte{0x20, 1})
		simdEmitI32Const(&b, 1)
		b.Write([]byte{0x6a, 0x21, 1})
		b.Write([]byte{0x20, 2})
		simdEmitI32Const(&b, 1)
		b.Write([]byte{0x6b, 0x22, 2, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, nil, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()

		mem := inst.Memory().UnsafeBytes()
		const base, n = 2048, 40
		for i := 0; i < n; i++ {
			mem[base+i] = byte(i)
		}
		if _, err := inst.Invoke("run", wago.I32(base), wago.I32(base), wago.I32(n)); err != nil {
			t.Fatalf("invoke: %v", err)
		}
		for i := 0; i < n; i++ {
			want := byte(i + 2)
			if mem[base+i] != want {
				t.Fatalf("idx %d: got %d, want %d (aliased multi-store dropped second update!)", i, mem[base+i], want)
			}
		}
	})

	// 9. Top-tested header-indirected array store loop:
	//    for (i = 0; i < n; i++) { ptr = mem[hdr+4]; mem[ptr + i*4] = val; }
	// Must handle (a) disjoint fast path, (b) self-aliasing where store overwrites [hdr+4],
	// and (c) 0-trip loop with OOB hdr (must NOT speculatively trap).
	t.Run("HeaderIndirectedArrayLoopSoundness", func(t *testing.T) {
		// params: (hdr i32, n i32, val i32), local 3: i i32
		var b bytes.Buffer
		b.Write([]byte{0x02, 0x40})                         // block
		b.Write([]byte{0x03, 0x40})                         // loop
		b.Write([]byte{0x20, 3, 0x20, 1, 0x4e, 0x0d, 0x01}) // if i >=s n break
		// mem[i32.load(hdr+4) + (i << 2)] = val
		b.Write([]byte{0x20, 0})
		simdEmitMemOp(&b, 0x28, 2, 4) // i32.load offset=4
		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 2)
		b.WriteByte(0x74) // i32.shl
		b.WriteByte(0x6a) // i32.add
		b.Write([]byte{0x20, 2})
		simdEmitMemOp(&b, 0x36, 2, 0) // i32.store
		// i = i + 1; br loop
		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 1)
		b.Write([]byte{0x6a, 0x21, 3, 0x0c, 0x00})
		b.Write([]byte{0x0b, 0x0b})

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, [][2]uint32{{1, 0x7f}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		mem := inst.Memory().UnsafeBytes()

		// (a) Disjoint case: hdr=64 -> dataPtr=1024, n=16, val=0x12345678
		binary.LittleEndian.PutUint32(mem[68:], 1024)
		if _, err := inst.Invoke("run", wago.I32(64), wago.I32(16), wago.I32(0x12345678)); err != nil {
			t.Fatalf("disjoint invoke: %v", err)
		}
		for i := 0; i < 16; i++ {
			if got := binary.LittleEndian.Uint32(mem[1024+i*4:]); got != 0x12345678 {
				t.Fatalf("disjoint idx %d: got 0x%x, want 0x12345678", i, got)
			}
		}

		// (b) Self-aliasing case: hdr=2048 -> [hdr+4]=2052 starts at 2048, val=3072.
		// iter 0 writes mem[2048]=3072; iter 1 writes mem[2052]=3072 (overwriting hdr+4!);
		// iter 2 reads new ptr=3072 and writes mem[3072+8]=3072!
		binary.LittleEndian.PutUint32(mem[2052:], 2048)
		binary.LittleEndian.PutUint32(mem[3080:], 0)
		if _, err := inst.Invoke("run", wago.I32(2048), wago.I32(3), wago.I32(3072)); err != nil {
			t.Fatalf("aliasing invoke: %v", err)
		}
		if got := binary.LittleEndian.Uint32(mem[3080:]); got != 3072 {
			t.Fatalf("aliasing redirect mem[3080]: got %d, want 3072", got)
		}

		// (c) Zero-trip with OOB hdr=0xFFFFFFF0 must NOT trap!
		if _, err := inst.Invoke("run", wago.I32(-16), wago.I32(0), wago.I32(99)); err != nil {
			t.Fatalf("zero-trip OOB hdr trapped unexpectedly: %v", err)
		}
	})

	// 10. 4x-unrolled 64B/iter out-of-order i64 struct copy with separate counter Phi:
	//     do { copy offsets 8,0,24,16,40,32,48,56; off += 64; cnt += 4; } while (cnt != lim)
	// Must handle (a) disjoint 256B copy and (b) overlapping dst = src + 8 (bails to scalar).
	t.Run("Unrolled64BOutOfOrderCopySoundness", func(t *testing.T) {
		// params: (dst i32, src i32, lim i32), locals: off(3) i32, cnt(4) i32
		var b bytes.Buffer
		b.Write([]byte{0x03, 0x40}) // loop
		offs := []int32{8, 0, 24, 16, 40, 32, 48, 56}
		for _, off := range offs {
			// dst + off_phi + off
			b.Write([]byte{0x20, 0, 0x20, 3, 0x6a})
			if off != 0 {
				simdEmitI32Const(&b, off)
				b.WriteByte(0x6a)
			}
			// i64.load(src + off_phi + off)
			b.Write([]byte{0x20, 1, 0x20, 3, 0x6a})
			if off != 0 {
				simdEmitI32Const(&b, off)
				b.WriteByte(0x6a)
			}
			simdEmitMemOp(&b, 0x29, 3, 0) // i64.load
			simdEmitMemOp(&b, 0x37, 3, 0) // i64.store
		}
		// off += 64; cnt += 4; br_if 0 (cnt != lim)
		b.Write([]byte{0x20, 3})
		simdEmitI32Const(&b, 64)
		b.Write([]byte{0x6a, 0x21, 3})
		b.Write([]byte{0x20, 4})
		simdEmitI32Const(&b, 4)
		b.Write([]byte{0x6a, 0x22, 4, 0x20, 2, 0x47, 0x0d, 0x00})
		b.WriteByte(0x0b)

		modBytes := simdBuildMemFuncModule([]byte{0x7f, 0x7f, 0x7f}, [][2]uint32{{2, 0x7f}}, b.Bytes())
		mod, err := wago.Compile(nil, modBytes)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		mem := inst.Memory().UnsafeBytes()

		// (a) Disjoint 256B copy (lim=16 -> 4 iters * 64B = 256B).
		for i := 0; i < 256; i++ {
			mem[1024+i] = byte((i*37 + 11) & 0xff)
			mem[2048+i] = 0
		}
		if _, err := inst.Invoke("run", wago.I32(2048), wago.I32(1024), wago.I32(16)); err != nil {
			t.Fatalf("disjoint invoke: %v", err)
		}
		for i := 0; i < 256; i++ {
			if mem[2048+i] != mem[1024+i] {
				t.Fatalf("disjoint byte %d: got %d, want %d", i, mem[2048+i], mem[1024+i])
			}
		}

		// (b) Overlapping dst = src + 8 (lim=8 -> 2 iters * 64B = 128B):
		// Verify exact match against scalar reference executing offsets in (8,0,24,16,40,32,48,56) order.
		ref := make([]byte, 256)
		for i := 0; i < 256; i++ {
			v := byte((i*19 + 3) & 0xff)
			mem[4096+i] = v
			ref[i] = v
		}
		for iter := 0; iter < 2; iter++ {
			base := iter * 64
			for _, off := range offs {
				copy(ref[8+base+int(off):8+base+int(off)+8], ref[base+int(off):base+int(off)+8])
			}
		}
		if _, err := inst.Invoke("run", wago.I32(4096+8), wago.I32(4096), wago.I32(8)); err != nil {
			t.Fatalf("overlap invoke: %v", err)
		}
		for i := 0; i < 256; i++ {
			if mem[4096+i] != ref[i] {
				t.Fatalf("overlap byte %d: got %d, want %d", i, mem[4096+i], ref[i])
			}
		}
	})
}
