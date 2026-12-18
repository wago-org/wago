//go:build arm64 && !tinygo

package wago_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	arm64be "github.com/wago-org/wago/src/core/compiler/backend/railshot/arm64"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	wago "github.com/wago-org/wago/src/wago"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func rawCode(body []byte) []byte {
	return append(wasmtest.ULEB(uint32(len(body))), body...)
}

func emitLocalGet(b *bytes.Buffer, idx uint32) {
	b.WriteByte(0x20)
	b.Write(wasmtest.ULEB(idx))
}

func emitLocalSet(b *bytes.Buffer, idx uint32) {
	b.WriteByte(0x21)
	b.Write(wasmtest.ULEB(idx))
}

func emitSLEB64(b *bytes.Buffer, v int64) {
	for {
		byteVal := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && byteVal&0x40 == 0) || (v == -1 && byteVal&0x40 != 0) {
			b.WriteByte(byteVal)
			return
		}
		b.WriteByte(byteVal | 0x80)
	}
}

func emitI32Const(b *bytes.Buffer, v int32) {
	b.WriteByte(0x41)
	emitSLEB64(b, int64(v))
}

func emitI64Const(b *bytes.Buffer, v int64) {
	b.WriteByte(0x42)
	emitSLEB64(b, v)
}

func emitF64Const(b *bytes.Buffer, v float64) {
	b.WriteByte(0x44)
	var raw [8]byte
	binary.LittleEndian.PutUint64(raw[:], math.Float64bits(v))
	b.Write(raw[:])
}

// build32LiveI32Module builds a Wasm module with 32 live i32 locals:
// 16 read-only loop-invariant i32 constants (derived from seed) + 16 mutated i32
// state variables updated in a loop of `iters` iterations, plus high-bit values
// and i64.extend_i32_u checks to guard upper-32 zero-extension invariants.
func build32LiveI32Module(nConst, nMut int) []byte {
	// Params: (iters: i32, seed: i32) -> i64
	// Locals: 0=iters, 1=seed, 2..2+nConst-1=ro, 2+nConst..2+nConst+nMut-1=mut, last=i
	totalExtra := nConst + nMut + 1
	roBase := uint32(2)
	mutBase := uint32(2 + nConst)
	iLocal := uint32(2 + nConst + nMut)

	var body bytes.Buffer
	// Local declarations: 1 group of totalExtra i32s
	body.Write(wasmtest.ULEB(1))
	body.Write(wasmtest.ULEB(uint32(totalExtra)))
	body.WriteByte(0x7f) // i32

	// Initialize ro[k] = (seed ^ (0x80000001 + k*0x01010101)) + k
	for k := 0; k < nConst; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(uint32(0x80000001)+uint32(k)*0x01010101))
		body.WriteByte(0x73) // i32.xor
		emitI32Const(&body, int32(k*17+3))
		body.WriteByte(0x6a) // i32.add
		emitLocalSet(&body, roBase+uint32(k))
	}
	// Initialize mut[k] = seed + (0x9e3779b9 * (k+1))
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(uint32(0x9e3779b9)*uint32(k+1)))
		body.WriteByte(0x6a) // i32.add
		emitLocalSet(&body, mutBase+uint32(k))
	}

	// loop
	body.WriteByte(0x03)
	body.WriteByte(0x40)
	for k := 0; k < nMut; k++ {
		// mut[k] = ((mut[k] ^ ro[k%nConst]) + mut[(k+1)%nMut]) ^ (mut[k] >> 5)
		emitLocalGet(&body, mutBase+uint32(k))
		if nConst > 0 {
			emitLocalGet(&body, roBase+uint32(k%nConst))
			body.WriteByte(0x73) // i32.xor
		}
		emitLocalGet(&body, mutBase+uint32((k+1)%nMut))
		body.WriteByte(0x6a) // i32.add
		emitLocalGet(&body, mutBase+uint32(k))
		emitI32Const(&body, 5)
		body.WriteByte(0x76) // i32.shr_u
		body.WriteByte(0x73) // i32.xor
		emitLocalSet(&body, mutBase+uint32(k))
	}
	// i = i + 1; br_if 0 (i < iters)
	emitLocalGet(&body, iLocal)
	emitI32Const(&body, 1)
	body.WriteByte(0x6a)
	body.WriteByte(0x22) // local.tee
	body.Write(wasmtest.ULEB(iLocal))
	emitLocalGet(&body, 0)
	body.WriteByte(0x49) // i32.lt_u
	body.WriteByte(0x0d) // br_if
	body.WriteByte(0x00)
	body.WriteByte(0x0b) // end loop

	// Combine all ro and mut using i64.extend_i32_u to catch any upper-32 pollution!
	emitI64Const(&body, 0)
	for k := 0; k < nConst; k++ {
		emitLocalGet(&body, roBase+uint32(k))
		body.WriteByte(0xad) // i64.extend_i32_u
		body.WriteByte(0x7c) // i64.add
	}
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, mutBase+uint32(k))
		body.WriteByte(0xad) // i64.extend_i32_u
		body.WriteByte(0x7c) // i64.add
	}
	body.WriteByte(0x0b) // end func

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(
			[]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I64}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(rawCode(body.Bytes()))),
	)
}

func ref32LiveI32(nConst, nMut int, iters, seed uint32) uint64 {
	ro := make([]uint32, nConst)
	mut := make([]uint32, nMut)
	for k := 0; k < nConst; k++ {
		ro[k] = (seed ^ (uint32(0x80000001) + uint32(k)*0x01010101)) + uint32(k*17+3)
	}
	for k := 0; k < nMut; k++ {
		mut[k] = seed + uint32(0x9e3779b9)*uint32(k+1)
	}
	for i := uint32(0); i < iters; i++ {
		for k := 0; k < nMut; k++ {
			v := mut[k]
			if nConst > 0 {
				v ^= ro[k%nConst]
			}
			v += mut[(k+1)%nMut]
			v ^= mut[k] >> 5
			mut[k] = v
		}
	}
	var sum uint64
	for _, v := range ro {
		sum += uint64(v)
	}
	for _, v := range mut {
		sum += uint64(v)
	}
	return sum
}

// build32LiveI64Module stresses 64-bit GP spills (Tier B1/B2 FP homes).
func build32LiveI64Module(nMut int) []byte {
	// Params: (iters: i32, seed: i64) -> i64
	mutBase := uint32(2)
	iLocal := uint32(2 + nMut)

	var body bytes.Buffer
	body.Write(wasmtest.ULEB(2))
	body.Write(wasmtest.ULEB(uint32(nMut)))
	body.WriteByte(0x7e) // i64
	body.Write(wasmtest.ULEB(1))
	body.WriteByte(0x7f) // i32

	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, 1)
		emitI64Const(&body, int64(uint64(0x9e3779b97f4a7c15)*uint64(k+1)))
		body.WriteByte(0x7c) // i64.add
		emitLocalSet(&body, mutBase+uint32(k))
	}

	body.WriteByte(0x03) // loop
	body.WriteByte(0x40)
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, mutBase+uint32(k))
		emitLocalGet(&body, mutBase+uint32((k+1)%nMut))
		body.WriteByte(0x7c) // i64.add
		emitLocalGet(&body, mutBase+uint32(k))
		emitI64Const(&body, 7)
		body.WriteByte(0x88) // i64.shr_u
		body.WriteByte(0x85) // i64.xor
		emitLocalSet(&body, mutBase+uint32(k))
	}
	emitLocalGet(&body, iLocal)
	emitI32Const(&body, 1)
	body.WriteByte(0x6a)
	body.WriteByte(0x22)
	body.Write(wasmtest.ULEB(iLocal))
	emitLocalGet(&body, 0)
	body.WriteByte(0x49)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)

	emitI64Const(&body, 0)
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, mutBase+uint32(k))
		body.WriteByte(0x85) // i64.xor
	}
	body.WriteByte(0x0b)

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(
			[]wasm.ValType{wasm.I32, wasm.I64}, []wasm.ValType{wasm.I64}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(rawCode(body.Bytes()))),
	)
}

func ref32LiveI64(nMut int, iters uint32, seed uint64) uint64 {
	mut := make([]uint64, nMut)
	for k := 0; k < nMut; k++ {
		mut[k] = seed + uint64(0x9e3779b97f4a7c15)*uint64(k+1)
	}
	for i := uint32(0); i < iters; i++ {
		for k := 0; k < nMut; k++ {
			mut[k] = (mut[k] + mut[(k+1)%nMut]) ^ (mut[k] >> 7)
		}
	}
	var acc uint64
	for _, v := range mut {
		acc ^= v
	}
	return acc
}

// buildMixedI32AndF64Module saturates BOTH GP (32 i32s) and FP (26 f64s) in a loop,
// forcing Tier A/C hi32/lo32 packing + Tier B2 overflow + parallel phi moves.
func buildMixedI32AndF64Module(nI32, nF64 int) []byte {
	// Params: (iters: i32, seed: i32) -> i64
	i32Base := uint32(2)
	f64Base := uint32(2 + nI32)
	iLocal := uint32(2 + nI32 + nF64)

	var body bytes.Buffer
	body.Write(wasmtest.ULEB(3))
	body.Write(wasmtest.ULEB(uint32(nI32)))
	body.WriteByte(0x7f) // i32
	body.Write(wasmtest.ULEB(uint32(nF64)))
	body.WriteByte(0x7c) // f64
	body.Write(wasmtest.ULEB(1))
	body.WriteByte(0x7f) // i32

	for k := 0; k < nI32; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(uint32(0x80000000)+uint32(k)*0x12345))
		body.WriteByte(0x6a)
		emitLocalSet(&body, i32Base+uint32(k))
	}
	for k := 0; k < nF64; k++ {
		emitF64Const(&body, float64(k+1)*0.25)
		emitLocalSet(&body, f64Base+uint32(k))
	}

	body.WriteByte(0x03) // loop
	body.WriteByte(0x40)
	// Mutate first half of i32s, keep second half read-only in loop
	half := nI32 / 2
	for k := 0; k < half; k++ {
		emitLocalGet(&body, i32Base+uint32(k))
		emitLocalGet(&body, i32Base+uint32(half+k))
		body.WriteByte(0x73) // xor
		emitLocalGet(&body, i32Base+uint32((k+1)%half))
		body.WriteByte(0x6a) // add
		emitLocalSet(&body, i32Base+uint32(k))
	}
	for k := 0; k < nF64; k++ {
		emitLocalGet(&body, f64Base+uint32(k))
		emitF64Const(&body, 0.125)
		body.WriteByte(0xa0) // f64.add
		emitLocalSet(&body, f64Base+uint32(k))
	}
	emitLocalGet(&body, iLocal)
	emitI32Const(&body, 1)
	body.WriteByte(0x6a)
	body.WriteByte(0x22)
	body.Write(wasmtest.ULEB(iLocal))
	emitLocalGet(&body, 0)
	body.WriteByte(0x49)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)

	// Sum all i32s (zero-extended) + truncated f64s
	emitI64Const(&body, 0)
	for k := 0; k < nI32; k++ {
		emitLocalGet(&body, i32Base+uint32(k))
		body.WriteByte(0xad) // i64.extend_i32_u
		body.WriteByte(0x7c)
	}
	for k := 0; k < nF64; k++ {
		emitLocalGet(&body, f64Base+uint32(k))
		body.WriteByte(0xb0) // i64.trunc_f64_s
		body.WriteByte(0x7c)
	}
	body.WriteByte(0x0b)

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(
			[]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I64}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(rawCode(body.Bytes()))),
	)
}

func refMixedI32AndF64(nI32, nF64 int, iters, seed uint32) uint64 {
	iv := make([]uint32, nI32)
	fv := make([]float64, nF64)
	for k := 0; k < nI32; k++ {
		iv[k] = seed + uint32(0x80000000) + uint32(k)*0x12345
	}
	for k := 0; k < nF64; k++ {
		fv[k] = float64(k+1) * 0.25
	}
	half := nI32 / 2
	for i := uint32(0); i < iters; i++ {
		for k := 0; k < half; k++ {
			iv[k] = (iv[k] ^ iv[half+k]) + iv[(k+1)%half]
		}
		for k := 0; k < nF64; k++ {
			fv[k] += 0.125
		}
	}
	var sum uint64
	for _, v := range iv {
		sum += uint64(v)
	}
	for _, v := range fv {
		sum += uint64(int64(v))
	}
	return sum
}

// buildCrossCallModule tests 28 live i32s across calls to a leaf helper that uses FP regs.
func buildCrossCallModule(nLive int) []byte {
	// func 0 (helper): (a: i32) -> i32  (uses f64 arithmetic to clobber caller FP regs)
	var helper bytes.Buffer
	helper.Write(wasmtest.ULEB(0)) // 0 extra locals
	emitLocalGet(&helper, 0)
	helper.WriteByte(0xb7) // f64.convert_i32_s
	emitF64Const(&helper, 3.0)
	helper.WriteByte(0xa0) // f64.add
	helper.WriteByte(0xaa) // i32.trunc_f64_s
	helper.WriteByte(0x0b)

	// func 1 (run): (iters: i32, seed: i32) -> i64
	vBase := uint32(2)
	iLocal := uint32(2 + nLive)
	var body bytes.Buffer
	body.Write(wasmtest.ULEB(1))
	body.Write(wasmtest.ULEB(uint32(nLive + 1)))
	body.WriteByte(0x7f) // i32

	for k := 0; k < nLive; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(k*31+7))
		body.WriteByte(0x6a)
		emitLocalSet(&body, vBase+uint32(k))
	}
	body.WriteByte(0x03) // loop
	body.WriteByte(0x40)
	// Call helper(v[0]) while all 28 i32s are live across the call
	emitLocalGet(&body, vBase)
	body.WriteByte(0x10) // call 0
	body.Write(wasmtest.ULEB(0))
	emitLocalSet(&body, vBase)
	for k := 1; k < nLive; k++ {
		emitLocalGet(&body, vBase+uint32(k))
		emitLocalGet(&body, vBase+uint32(k-1))
		body.WriteByte(0x73) // xor
		emitLocalSet(&body, vBase+uint32(k))
	}
	emitLocalGet(&body, iLocal)
	emitI32Const(&body, 1)
	body.WriteByte(0x6a)
	body.WriteByte(0x22)
	body.Write(wasmtest.ULEB(iLocal))
	emitLocalGet(&body, 0)
	body.WriteByte(0x49)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)

	emitI64Const(&body, 0)
	for k := 0; k < nLive; k++ {
		emitLocalGet(&body, vBase+uint32(k))
		body.WriteByte(0xad) // i64.extend_i32_u
		body.WriteByte(0x7c)
	}
	body.WriteByte(0x0b)

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(
			wasmtest.FuncType([]wasm.ValType{wasm.I32}, []wasm.ValType{wasm.I32}),
			wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I64}),
		)),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0), wasmtest.ULEB(1))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 1))),
		wasmtest.Section(10, wasmtest.Vec(rawCode(helper.Bytes()), rawCode(body.Bytes()))),
	)
}

func refCrossCall(nLive int, iters, seed uint32) uint64 {
	v := make([]uint32, nLive)
	for k := 0; k < nLive; k++ {
		v[k] = seed + uint32(k*31+7)
	}
	for i := uint32(0); i < iters; i++ {
		v[0] = uint32(int32(float64(int32(v[0])) + 3.0))
		for k := 1; k < nLive; k++ {
			v[k] ^= v[k-1]
		}
	}
	var sum uint64
	for _, x := range v {
		sum += uint64(x)
	}
	return sum
}

func TestAltHomeStressCorrectness(t *testing.T) {
	prevAudit := arm64be.SetAltHomeAuditEnabled(true)
	defer arm64be.SetAltHomeAuditEnabled(prevAudit)
	arm64be.GlobalAltHomeAudit.Reset()

	t.Run("32LiveI32_24RO_8Mut_TierA", func(t *testing.T) {
		arm64be.GlobalAltHomeAudit.Reset()
		mod, err := wago.Compile(nil, build32LiveI32Module(24, 8))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(200), wago.I32(0x13579BDF))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := ref32LiveI32(24, 8, 200, 0x13579BDF)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
		if os.Getenv("WAGO_ARM64_ALT_HOME") != "off" &&
			arm64be.GlobalAltHomeAudit.PromotedTierA.Load()+
				arm64be.GlobalAltHomeAudit.PromotedTierB1.Load()+
				arm64be.GlobalAltHomeAudit.PromotedTierB2.Load()+
				arm64be.GlobalAltHomeAudit.PromotedTierC.Load() == 0 {
			t.Fatalf("expected alternate spill-home promotion for 32LiveI32_24RO_8Mut_TierA, got %s", arm64be.GlobalAltHomeAudit.Summary())
		}
	})

	t.Run("32LiveI32_16RO_16Mut", func(t *testing.T) {
		mod, err := wago.Compile(nil, build32LiveI32Module(16, 16))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(200), wago.I32(0x13579BDF))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := ref32LiveI32(16, 16, 200, 0x13579BDF)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
	})

	t.Run("36LiveI32_0RO_36Mut", func(t *testing.T) {
		mod, err := wago.Compile(nil, build32LiveI32Module(0, 36))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(150), wago.I32(0x2468ACE0))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := ref32LiveI32(0, 36, 150, 0x2468ACE0)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
	})

	t.Run("32LiveI64", func(t *testing.T) {
		mod, err := wago.Compile(nil, build32LiveI64Module(32))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(200), wago.I64(0x1122334455667788))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := ref32LiveI64(32, 200, 0x1122334455667788)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
	})

	t.Run("32I32_And_26F64", func(t *testing.T) {
		mod, err := wago.Compile(nil, buildMixedI32AndF64Module(32, 26))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(100), wago.I32(0x76543210))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := refMixedI32AndF64(32, 26, 100, 0x76543210)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
	})

	t.Run("CrossCall28LiveI32", func(t *testing.T) {
		mod, err := wago.Compile(nil, buildCrossCallModule(28))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		defer inst.Close()
		out, err := inst.Invoke("run", wago.I32(50), wago.I32(12345))
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		want := refCrossCall(28, 50, 12345)
		if got := uint64(wago.AsI64(out[0])); got != want {
			t.Fatalf("got %#x, want %#x", got, want)
		}
	})
}

func TestAltHomeCorpusAudit(t *testing.T) {
	if os.Getenv("WAGO_ARM64_ALT_HOME_AUDIT") != "1" {
		t.Skip("set WAGO_ARM64_ALT_HOME_AUDIT=1 to run corpus spill audit")
	}
	arm64be.GlobalAltHomeAudit.Reset()
	root := filepath.Clean("../../corpus/workloads")
	var compiled, failed int
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || filepath.Ext(path) != ".wasm" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if _, err := wago.Compile(nil, raw); err != nil {
			t.Errorf("compile %s: %v", path, err)
			failed++
		} else {
			compiled++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if compiled == 0 {
		t.Fatalf("no .wasm files found under %s", root)
	}
	if failed > 0 {
		t.Fatalf("corpus audit: %d/%d failed compilations", failed, compiled+failed)
	}
	t.Logf("corpus audit: compiled=%d failed=%d | %s", compiled, failed, arm64be.GlobalAltHomeAudit.Summary())
}

func BenchmarkAltHome32LiveI32_16RO_16Mut(b *testing.B) {
	mod, err := wago.Compile(nil, build32LiveI32Module(16, 16))
	if err != nil {
		b.Fatal(err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		b.Fatal(err)
	}
	want := ref32LiveI32(16, 16, 2000, 0x13579BDF)
	out, err := fn.Invoke(wago.I32(2000), wago.I32(0x13579BDF))
	if err != nil || uint64(wago.AsI64(out[0])) != want {
		b.Fatalf("oracle mismatch: err=%v got=%v want=%#x", err, out, want)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fn.Invoke(wago.I32(2000), wago.I32(0x13579BDF)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAltHome36LiveI32_Mut(b *testing.B) {
	mod, err := wago.Compile(nil, build32LiveI32Module(0, 36))
	if err != nil {
		b.Fatal(err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		b.Fatal(err)
	}
	want := ref32LiveI32(0, 36, 2000, 0x2468ACE0)
	out, err := fn.Invoke(wago.I32(2000), wago.I32(0x2468ACE0))
	if err != nil || uint64(wago.AsI64(out[0])) != want {
		b.Fatalf("oracle mismatch: err=%v got=%v want=%#x", err, out, want)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fn.Invoke(wago.I32(2000), wago.I32(0x2468ACE0)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAltHome32LiveI64(b *testing.B) {
	mod, err := wago.Compile(nil, build32LiveI64Module(32))
	if err != nil {
		b.Fatal(err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		b.Fatal(err)
	}
	want := ref32LiveI64(32, 2000, 0x1122334455667788)
	out, err := fn.Invoke(wago.I32(2000), wago.I64(0x1122334455667788))
	if err != nil || uint64(wago.AsI64(out[0])) != want {
		b.Fatalf("oracle mismatch: err=%v got=%v want=%#x", err, out, want)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fn.Invoke(wago.I32(2000), wago.I64(0x1122334455667788)); err != nil {
			b.Fatal(err)
		}
	}
}

// buildPureI32LoopModule returns i32 (no i64.extend_i32_u) so all 16 read-only
// i32 locals are eligible as Tier-A hi32 hosts.
func buildPureI32LoopModule(nConst, nMut int) []byte {
	totalExtra := nConst + nMut + 1
	roBase := uint32(2)
	mutBase := uint32(2 + nConst)
	iLocal := uint32(2 + nConst + nMut)

	var body bytes.Buffer
	body.Write(wasmtest.ULEB(1))
	body.Write(wasmtest.ULEB(uint32(totalExtra)))
	body.WriteByte(0x7f) // i32

	for k := 0; k < nConst; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(uint32(0x80000001)+uint32(k)*0x01010101))
		body.WriteByte(0x73) // i32.xor
		emitI32Const(&body, int32(k*17+3))
		body.WriteByte(0x6a) // i32.add
		emitLocalSet(&body, roBase+uint32(k))
	}
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, 1)
		emitI32Const(&body, int32(uint32(0x9e3779b9)*uint32(k+1)))
		body.WriteByte(0x6a)
		emitLocalSet(&body, mutBase+uint32(k))
	}

	body.WriteByte(0x03) // loop
	body.WriteByte(0x40)
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, mutBase+uint32(k))
		if nConst > 0 {
			emitLocalGet(&body, roBase+uint32(k%nConst))
			body.WriteByte(0x73)
		}
		emitLocalGet(&body, mutBase+uint32((k+1)%nMut))
		body.WriteByte(0x6a)
		emitLocalGet(&body, mutBase+uint32(k))
		emitI32Const(&body, 5)
		body.WriteByte(0x76)
		body.WriteByte(0x73)
		emitLocalSet(&body, mutBase+uint32(k))
	}
	emitLocalGet(&body, iLocal)
	emitI32Const(&body, 1)
	body.WriteByte(0x6a)
	body.WriteByte(0x22)
	body.Write(wasmtest.ULEB(iLocal))
	emitLocalGet(&body, 0)
	body.WriteByte(0x49)
	body.WriteByte(0x0d)
	body.WriteByte(0x00)
	body.WriteByte(0x0b)

	emitI32Const(&body, 0)
	for k := 0; k < nConst; k++ {
		emitLocalGet(&body, roBase+uint32(k))
		body.WriteByte(0x6a) // i32.add
	}
	for k := 0; k < nMut; k++ {
		emitLocalGet(&body, mutBase+uint32(k))
		body.WriteByte(0x6a) // i32.add
	}
	body.WriteByte(0x0b)

	return wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType(
			[]wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}))),
		wasmtest.Section(3, wasmtest.Vec(wasmtest.ULEB(0))),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("run", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(rawCode(body.Bytes()))),
	)
}

func BenchmarkAltHomePureI32_16RO_16Mut(b *testing.B) {
	mod, err := wago.Compile(nil, buildPureI32LoopModule(16, 16))
	if err != nil {
		b.Fatal(err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		b.Fatal(err)
	}
	want := uint32(ref32LiveI32(16, 16, 2000, 0x13579BDF))
	out, err := fn.Invoke(wago.I32(2000), wago.I32(0x13579BDF))
	if err != nil || uint32(wago.AsI32(out[0])) != want {
		b.Fatalf("oracle mismatch: err=%v got=%v want=%#x", err, out, want)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fn.Invoke(wago.I32(2000), wago.I32(0x13579BDF)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAltHomeMixed32I32_26F64(b *testing.B) {
	mod, err := wago.Compile(nil, buildMixedI32AndF64Module(32, 26))
	if err != nil {
		b.Fatal(err)
	}
	inst, err := wago.Instantiate(mod, wago.InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	fn, err := inst.WasmFunc("run")
	if err != nil {
		b.Fatal(err)
	}
	want := refMixedI32AndF64(32, 26, 2000, 0x76543210)
	out, err := fn.Invoke(wago.I32(2000), wago.I32(0x76543210))
	if err != nil || uint64(wago.AsI64(out[0])) != want {
		b.Fatalf("oracle mismatch: err=%v got=%v want=%#x", err, out, want)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fn.Invoke(wago.I32(2000), wago.I32(0x76543210)); err != nil {
			b.Fatal(err)
		}
	}
}
