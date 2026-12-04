//go:build !tinygo && !wago_target_tinygo

package wago

import (
	"bytes"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/tests/support/wasmtest"
)

func TestARM64LargePrivateZeroFill(t *testing.T) {
	const threshold = 256 << 10
	// (param i32 i32) (memory.fill (local.get 0) (i32.const 256) (local.get 1))
	// The low byte is zero even though the constant is not zero.
	body := []byte{0, 0x20, 0, 0x41, 0x80, 0x02, 0x20, 1, 0xfc, 0x0b, 0, 0x0b}
	module := wasmtest.Module(
		wasmtest.Section(1, wasmtest.Vec(wasmtest.FuncType([]wasm.ValType{wasm.I32, wasm.I32}, nil))),
		wasmtest.Section(3, wasmtest.Vec([]byte{0})),
		wasmtest.Section(5, wasmtest.Vec([]byte{1, 16, 16})),
		wasmtest.Section(7, wasmtest.Vec(wasmtest.ExportEntry("memory", 2, 0), wasmtest.ExportEntry("fill", 0, 0))),
		wasmtest.Section(10, wasmtest.Vec(append(wasmtest.ULEB(uint32(len(body))), body...))),
	)
	compiled, err := Compile(NewRuntimeConfig().WithBoundsChecks(BoundsChecksExplicit), module)
	if err != nil {
		t.Fatal(err)
	}
	defer compiled.Close()
	in, err := Instantiate(compiled)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	view := in.Memory().UnsafeBytes()
	if len(view) != 1<<20 {
		t.Fatalf("linear memory has %d bytes, want 1 MiB", len(view))
	}
	pattern := bytes.Repeat([]byte{0x93}, len(view))
	zeros := make([]byte, len(view))
	for _, tc := range []struct{ offset, size int }{{1, threshold - 1}, {1, threshold}, {3901, 776707}, {0, len(view)}} {
		copy(view, pattern)
		before := privateZeroResidentPages(t, view)
		if _, err := in.Invoke("fill", uint64(tc.offset), uint64(tc.size)); err != nil {
			t.Fatal(err)
		}
		// Read residency before the byte checks can fault zero pages back in.
		after := privateZeroResidentPages(t, view)
		switch {
		case before < 0 || after < 0:
		case tc.size < threshold && after != before:
			t.Errorf("below-threshold fill reclaimed %d pages", before-after)
		case tc.size >= threshold && before-after < tc.size/4096-2:
			t.Errorf("fill of %d bytes reclaimed %d pages", tc.size, before-after)
		}
		end := tc.offset + tc.size
		if !bytes.Equal(view[:tc.offset], pattern[:tc.offset]) || !bytes.Equal(view[end:], pattern[end:]) ||
			!bytes.Equal(view[tc.offset:end], zeros[:tc.size]) {
			t.Fatalf("wrong bytes after fill at %d for %d bytes", tc.offset, tc.size)
		}
	}
	copy(view, pattern)
	if _, err := in.Invoke("fill", 1, uint64(len(view))); err == nil || !bytes.Equal(view, pattern) {
		t.Fatal("out-of-bounds fill must trap before any write")
	}
}

func privateZeroResidentPages(t *testing.T, view []byte) int {
	t.Helper()
	const page = 4096
	if syscall.Getpagesize() != page {
		return -1
	}
	first := uintptr(unsafe.Pointer(unsafe.SliceData(view)))
	lo := first &^ (page - 1)
	hi := (first + uintptr(len(view)) + page - 1) &^ (page - 1)
	states := make([]byte, (hi-lo)/page)
	_, _, errno := syscall.Syscall(syscall.SYS_MINCORE, lo, hi-lo, uintptr(unsafe.Pointer(unsafe.SliceData(states))))
	runtime.KeepAlive(view)
	if errno != 0 {
		t.Logf("mincore unavailable: %v", errno)
		return -1
	}
	pages := 0
	for _, state := range states {
		pages += int(state & 1)
	}
	return pages
}
