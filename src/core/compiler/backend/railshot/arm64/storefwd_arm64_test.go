//go:build (linux || darwin) && arm64

package arm64

import (
	"encoding/binary"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

// storeFwdModuleArm64 builds f(a i32, v i32) i32 that stores an owned computed
// value to mem[a] and immediately reloads it from the same local address+offset
// (mem[a] = v + 5; return mem[a]) — the exact-width store-forwarding shape.
func storeFwdModuleArm64(t *testing.T) *wasm.Module {
	return modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, []byte{
		0x00,       // 0 locals
		0x20, 0x00, // local.get 0 (a)
		0x20, 0x01, // local.get 1 (v)
		0x41, 0x05, // i32.const 5
		0x6a,             // i32.add → v+5 (owned)
		0x36, 0x02, 0x00, // i32.store align=2 off=0
		0x20, 0x00, // local.get 0 (a)
		0x28, 0x02, 0x00, // i32.load align=2 off=0 (forwarded)
		0x0b, // end
	})
}

func TestStoreForwardExecArm64(t *testing.T) {
	m := storeFwdModuleArm64(t)
	for _, tc := range []struct{ a, v, want int32 }{
		{0, 42, 47}, {16, 100, 105}, {64, -5, 0},
	} {
		if got := runArm64(t, m, tc.a, tc.v); got != tc.want {
			t.Errorf("f(%d,%d) = %d, want %d", tc.a, tc.v, got, tc.want)
		}
	}
}

func TestStoreForwardFiresArm64(t *testing.T) {
	m := storeFwdModuleArm64(t)
	s := compileWithStats(t, m, false).Funcs[0]
	if got := s.Peephole["linear-store-load-fwd"]; got != 1 {
		t.Fatalf("linear-store-load-fwd = %d, want 1 (all: %v)", got, s.Peephole)
	}
}

func repeatedAddressStoreFwdModuleArm64(t *testing.T) *wasm.Module {
	// mem[((a & 8191) << 2) + 1] = v; return mem[same expression]. The
	// deliberately unaligned address also exercises guard-mode span handling.
	address := []byte{0x20, 0x00, 0x41, 0xff, 0x3f, 0x71, 0x41, 0x02, 0x74, 0x41, 0x01, 0x6a}
	body := append([]byte{0x00}, address...)
	body = append(body, 0x20, 0x01, 0x36, 0x00, 0x00)
	body = append(body, address...)
	body = append(body, 0x28, 0x00, 0x00, 0x0b)
	return modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
}

func TestRepeatedAddressStoreForwardArm64(t *testing.T) {
	m := repeatedAddressStoreFwdModuleArm64(t)
	for _, tc := range []struct{ a, v int32 }{{0, 42}, {8191, -7}, {8192, 99}, {123456, 0x12345678}} {
		if got := runArm64(t, m, tc.a, tc.v); got != tc.v {
			t.Fatalf("f(%d,%d) = %d, want %d", tc.a, tc.v, got, tc.v)
		}
	}
	if diagnosticsEnabled {
		for _, guard := range []bool{false, true} {
			s := compileWithStats(t, m, guard).Funcs[0]
			if got := s.Peephole["repeated-store-load-fwd"]; got != 1 {
				t.Fatalf("guard=%t: repeated-store-load-fwd = %d, want 1 (all: %v)", guard, got, s.Peephole)
			}
		}
		var stats ModuleStats
		cm, err := CompileModuleWith(m, CompileOptions{Stats: &stats, Optimizations: map[string]bool{"store-forward": false}})
		if err != nil {
			t.Fatal(err)
		}
		defer cm.CodeImage.Close()
		if got := stats.Funcs[0].Peephole["repeated-store-load-fwd"]; got != 0 {
			t.Fatalf("disabled: repeated-store-load-fwd = %d, want 0", got)
		}
	}
	for _, enabled := range []bool{false, true} {
		cm, err := CompileModuleWith(m, CompileOptions{ElideBoundsChecks: true, Optimizations: map[string]bool{"store-forward": enabled}})
		if err != nil {
			t.Fatal(err)
		}
		loads, stores := 0, 0
		const regs = uint32(31<<16 | 31<<5 | 31)
		for i := 0; i+4 <= len(cm.Code); i += 4 {
			word := binary.LittleEndian.Uint32(cm.Code[i:]) &^ regs
			if word == 0xb8606800 {
				loads++
			}
			if word == 0xb8206800 {
				stores++
			}
		}
		cm.CodeImage.Close()
		wantLoads := 1
		if enabled {
			wantLoads = 0
		}
		if stores != 1 || loads != wantLoads {
			t.Fatalf("enabled=%t: stores=%d loads=%d, want 1,%d", enabled, stores, loads, wantLoads)
		}
	}
}

func TestRepeatedAddressStoreForwardPreservesStoreTrapArm64(t *testing.T) {
	address := []byte{0x20, 0x00, 0x41, 0x01, 0x6a}
	body := append([]byte{0x00}, address...)
	body = append(body, 0x20, 0x01, 0x36, 0x00, 0x00)
	body = append(body, address...)
	body = append(body, 0x28, 0x00, 0x00, 0x0b)
	m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
	// The ordinary bounds-checking path must still execute the real store. Guard
	// mode is compiled above, but this small-memory helper does not install its
	// fault boundary at the logical 64-KiB end.
	if _, err := runArm64WrapperWithOptions(t, m, CompileOptions{}, 65534, 7); err == nil {
		t.Fatal("out-of-bounds store did not trap")
	}
}

func TestRepeatedAddressStoreForwardSnapshotsBorrowedValueArm64(t *testing.T) {
	address := []byte{0x20, 0x00, 0x41, 0x01, 0x6a}
	body := append([]byte{0x00}, address...)
	body = append(body, 0x20, 0x01, 0x36, 0x00, 0x00)
	body = append(body, address...)
	body = append(body,
		0x28, 0x00, 0x00, // forwarded i32.load remains on the operand stack
		0x41, 0xe3, 0x00, 0x21, 0x01, // overwrite the stored-value source local with 99
		0x0b,
	)
	m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
	for _, value := range []int32{0, 7, -1, 0x12345678} {
		if got := runArm64(t, m, 16, value); got != value {
			t.Fatalf("forwarded value %d became %d after source-local overwrite", value, got)
		}
	}
	if diagnosticsEnabled {
		s := compileWithStats(t, m, true).Funcs[0]
		if got := s.Peephole["repeated-store-load-borrow"]; got != 1 {
			t.Fatalf("repeated-store-load-borrow = %d, want 1 (all: %v)", got, s.Peephole)
		}
	}
}

func TestNarrowStoreForwardArm64(t *testing.T) {
	for _, tc := range []struct {
		name          string
		store, load   byte
		align, offset byte
		want          int32
		forwards      int
	}{
		{name: "signed byte", store: 0x3a, load: 0x2c, want: -128, forwards: 1},
		{name: "unsigned byte", store: 0x3a, load: 0x2d, want: 128, forwards: 1},
		{name: "signed halfword", store: 0x3b, load: 0x2e, align: 1, want: -128, forwards: 1},
		{name: "unsigned halfword", store: 0x3b, load: 0x2f, align: 1, want: 65408, forwards: 1},
		{name: "different offset", store: 0x3a, load: 0x2c, offset: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, []byte{
				0x00,                         // no locals
				0x20, 0x00, 0x41, 0x03, 0x71, // address: local.get 0 & 3
				0x20, 0x01, // value: local.get 1
				tc.store, tc.align, 0x00,
				0x20, 0x00, 0x41, 0x03, 0x71, // same address expression
				tc.load, tc.align, tc.offset,
				0x0b,
			})
			if got := runArm64(t, m, 17, 0x12ff80); got != tc.want {
				t.Fatalf("result = %d, want %d", got, tc.want)
			}
			if diagnosticsEnabled {
				if got := compileWithStats(t, m, false).Funcs[0].Peephole["narrow-store-load-fwd"]; got != tc.forwards {
					t.Fatalf("narrow-store-load-fwd = %d, want %d", got, tc.forwards)
				}
			}
		})
	}
}

func TestNarrowStoreForwardElidesExtensionOnlyWithinRange(t *testing.T) {
	for _, tc := range []struct {
		name           string
		store, load    byte
		mask, subtract int32
		addAfter       int32
		preserves      bool
		elidesBias     bool
	}{
		{"signed byte", 0x3a, 0x2c, 0xff, 128, 0, true, false},
		{"signed byte below minimum", 0x3a, 0x2c, 0xff, 129, 129, false, false},
		{"signed byte above maximum", 0x3a, 0x2c, 0xff, 127, 127, false, false},
		{"unsigned byte", 0x3a, 0x2d, 0xff, 0, 0, true, false},
		{"unsigned byte wraps", 0x3a, 0x2d, 0xff, 1, 0, false, false},
		{"signed halfword", 0x3b, 0x2e, 0xffff, 32768, 0, true, false},
		{"unsigned halfword", 0x3b, 0x2f, 0xffff, 0, 0, true, false},
		{"signed byte opposing bias", 0x3a, 0x2c, 0xff, 128, 128, true, true},
		{"signed byte different bias", 0x3a, 0x2c, 0xff, 128, 127, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte{0, 0x20, 0, 0x20, 1, 0x41}
			body = append(body, wasmtest.SLEB32(tc.mask)...)
			body = append(body, 0x71)
			if tc.subtract != 0 {
				body = append(body, 0x41)
				body = append(body, wasmtest.SLEB32(tc.subtract)...)
				body = append(body, 0x6b)
			}
			body = append(body, tc.store, 0, 0, 0x20, 0, tc.load, 0, 0)
			if tc.addAfter != 0 {
				body = append(body, 0x41)
				body = append(body, wasmtest.SLEB32(tc.addAfter)...)
				body = append(body, 0x6a)
			}
			body = append(body, 0x0b)
			m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
			for _, input := range []int32{0, 1, -1, tc.mask - 1, 1 << 30} {
				want := (input & tc.mask) - tc.subtract
				switch tc.load {
				case 0x2c:
					want = int32(int8(want))
				case 0x2d:
					want = int32(uint8(want))
				case 0x2e:
					want = int32(int16(want))
				case 0x2f:
					want = int32(uint16(want))
				}
				want += tc.addAfter
				if got := runArm64(t, m, 16, input); got != want {
					t.Fatalf("input %d returned %d, want %d", input, got, want)
				}
			}
			if diagnosticsEnabled {
				stats := compileWithStats(t, m, false).Funcs[0].Peephole
				if stats["narrow-store-load-fwd"] != 1 || (stats["narrow-store-load-extend-elide"] == 1) != tc.preserves {
					t.Fatalf("expected forwarding with extension elision = %t, got %v", tc.preserves, stats)
				}
				if (stats["narrow-store-load-bias-elide"] == 1) != tc.elidesBias {
					t.Fatalf("expected bias cancellation = %t, got %v", tc.elidesBias, stats)
				}
			}
		})
	}
}

func TestSizeStoreForwardCompactionClearsDeadByteLedgerArm64(t *testing.T) {
	requireCompilerDiagnostics(t)
	a := &a64.Asm{}
	a.Store64(a64.X0, a64.SP, 0)
	a.Load64(a64.X0, a64.SP, 0)
	stats := &CodegenStats{}
	f := fn{a: a, sc: &scratch{}, stats: stats}
	if !f.forwardStoreLoadAt(a.B, len(a.B), 0, nil, true) {
		t.Fatal("same-register store/load did not forward")
	}
	if got := stats.NativeSize.StoreLoadNopBytes; got != 4 {
		t.Fatalf("pre-compaction store/load NOP bytes = %d, want 4", got)
	}
	offsets, err := shared.NewOffsetMap(len(a.B), []shared.DeletedRange{{Off: 4, Len: 4}})
	if err != nil {
		t.Fatal(err)
	}
	f.remapNativeSizeStats(&offsets, 0, 0)
	if got := stats.NativeSize.StoreLoadNopBytes; got != 0 {
		t.Fatalf("post-compaction store/load NOP bytes = %d, want 0", got)
	}
}

func TestStoreForwardKillSwitchEquivalentArm64(t *testing.T) {
	defer func(prev bool) { linearStoreForwardEnabled = prev }(linearStoreForwardEnabled)
	for _, tc := range []struct{ a, v int32 }{{0, 42}, {32, 7}, {8, -100}} {
		linearStoreForwardEnabled = true
		on := runArm64(t, storeFwdModuleArm64(t), tc.a, tc.v)
		linearStoreForwardEnabled = false
		off := runArm64(t, storeFwdModuleArm64(t), tc.a, tc.v)
		if on != off {
			t.Fatalf("f(%d,%d): on=%d off=%d", tc.a, tc.v, on, off)
		}
	}
}
