//go:build (linux || darwin || windows) && amd64

package amd64

import (
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
	"golang.org/x/sys/cpu"
)

func TestConstantFloatDivisionTailBound(t *testing.T) {
	for n := 2; n <= 65535; n++ {
		y := float64(n)
		hi := 1 / y
		lo := math.FMA(-y, hi, 1) / y
		if lo != 0 && math.Abs(lo) <= math.Ldexp(1, -84) {
			t.Fatalf("divisor=%d tail=%g falls outside the guarded range", n, lo)
		}
	}
}

func TestConstantFloatDivision(t *testing.T) {
	if !cpu.X86.HasAVX || !cpu.X86.HasFMA {
		t.Skip("host has no FMA")
	}
	old := constantFloatDivisionEnabled
	constantFloatDivisionEnabled = true
	defer func() { constantFloatDivisionEnabled = old }()
	for _, divisor := range []float64{3, 5, 7, 9, 10, 60, 100, 120, 257, 65535} {
		t.Run(fmt.Sprint(divisor), func(t *testing.T) { testConstantFloatDivision(t, divisor) })
	}
	body := []byte{0, 0x03, 0x40, 0x20, 0, 0x44, 0, 0, 0, 0, 0, 0, 0x20, 0x40, 0xa3, 0x21, 0, 0x0b, 0x20, 0, 0x0b}
	m := mod1(t, []wasm.ValType{wasm.F64}, []wasm.ValType{wasm.F64}, body)
	cm, err := CompileModuleWith(m, CompileOptions{AMD64FeaturesSet: true, AMD64Features: shared.AMD64AVX | shared.AMD64FMA})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	if cm.RequiredAMD64Features&uint32(shared.AMD64FMA) != 0 {
		t.Fatal("exact reciprocal unnecessarily requires FMA")
	}
}

func testConstantFloatDivision(t *testing.T, divisor float64) {
	body := []byte{0, 0x03, 0x40, 0x20, 0, 0x44, 0, 0, 0, 0, 0, 0, 0x22, 0x40, 0xa3, 0x21, 0, 0x0b, 0x20, 0, 0x0b}
	binary.LittleEndian.PutUint64(body[6:14], math.Float64bits(divisor))
	m := mod1(t, []wasm.ValType{wasm.F64}, []wasm.ValType{wasm.F64}, body)
	var fallbackStats ModuleStats
	fallback, err := CompileModuleWith(m, CompileOptions{AMD64FeaturesSet: true, Stats: optionalTestStats(&fallbackStats)})
	if err != nil {
		t.Fatal(err)
	}
	fallback.CodeImage.Close()
	if fallback.RequiredAMD64Features != 0 || diagnosticsEnabled && fallbackStats.Funcs[0].Peephole["constant-float-div-fma"] != 0 {
		t.Fatal("fast path admitted without FMA")
	}
	var stats ModuleStats
	cm, err := CompileModuleWith(m, CompileOptions{AMD64FeaturesSet: true, AMD64Features: shared.AMD64AVX | shared.AMD64FMA, Stats: optionalTestStats(&stats)})
	if err != nil {
		t.Fatal(err)
	}
	defer cm.CodeImage.Close()
	wantFeatures := uint32(shared.AMD64AVX | shared.AMD64FMA)
	if cm.RequiredAMD64Features&wantFeatures != wantFeatures {
		t.Fatalf("required features=%x, want %x", cm.RequiredAMD64Features, wantFeatures)
	}
	if diagnosticsEnabled && stats.Funcs[0].Peephole["constant-float-div-fma"] == 0 {
		t.Fatal("fast path was not emitted")
	}
	eng, err := rt.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	jm, err := rt.NewJobMemory(65536)
	if err != nil {
		t.Fatal(err)
	}
	defer jm.Close()
	ar, err := rt.NewArena(4096)
	if err != nil {
		t.Fatal(err)
	}
	defer ar.Close()
	code, entry, err := rt.MapCode(cm.Code)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Unmap(code)
	args, results, trap := ar.Alloc(8), ar.Alloc(8), ar.Alloc(rt.TrapBufferBytes)
	check := func(bits uint64) {
		binary.LittleEndian.PutUint64(args, bits)
		if err := eng.Call(entry+uintptr(cm.Entry[0]), args, jm.LinearMemory(), trap, results); err != nil {
			t.Fatal(err)
		}
		got := binary.LittleEndian.Uint64(results)
		want := math.Float64bits(math.Float64frombits(bits) / divisor)
		if math.IsNaN(math.Float64frombits(want)) && math.IsNaN(math.Float64frombits(got)) {
			return
		}
		if got != want {
			t.Fatalf("input=%016x got=%016x want=%016x", bits, got, want)
		}
	}
	for _, sign := range []uint64{0, 1 << 63} {
		for _, exponent := range []uint64{0, 1, 127, 128, 129, 1023, 2045, 2046, 2047} {
			for _, fraction := range []uint64{0, 1, (1 << 52) - 1, 1 << 51} {
				check(sign | exponent<<52 | fraction)
			}
		}
	}
	s := uint64(0x84222325f1234567)
	for i := 0; i < 250000; i++ {
		s ^= s << 13
		s ^= s >> 7
		s ^= s << 17
		check(s)
	}
}

func TestConstantFloatDivisionStackResult(t *testing.T) {
	if !cpu.X86.HasAVX || !cpu.X86.HasFMA {
		t.Skip("host has no FMA")
	}
	old := constantFloatDivisionEnabled
	constantFloatDivisionEnabled = true
	defer func() { constantFloatDivisionEnabled = old }()
	body := []byte{0, 0x03, 0x40, 0x20, 0, 0x44, 0, 0, 0, 0, 0, 0, 0x22, 0x40, 0xa3, 0x9a, 0x9a, 0x21, 0, 0x0b, 0x20, 0, 0x0b}
	m := mod1(t, []wasm.ValType{wasm.F64}, []wasm.ValType{wasm.F64}, body)
	opts := CompileOptions{AMD64FeaturesSet: true, AMD64Features: shared.AMD64AVX | shared.AMD64FMA}
	for _, bits := range []uint64{0, 1 << 63, 1, 65 << 52, 0x3ff0000000000000, 0x7fefffffffffffff} {
		got, err := runLoopLocalParamsAMD64(t, m, opts, bits)
		want := math.Float64bits(math.Float64frombits(bits) / 9)
		if err != nil || got != want {
			t.Fatalf("input=%016x got=%016x want=%016x err=%v", bits, got, want, err)
		}
	}
}
