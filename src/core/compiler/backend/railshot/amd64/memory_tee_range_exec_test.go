//go:build (linux || darwin || windows) && amd64

package amd64

import (
	"errors"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	rt "github.com/wago-org/wago/src/core/runtime"
)

func TestMemoryMinimumBoundsTeeRangeBranchAndTrap(t *testing.T) {
	old := teeMinimumRangeEnabled
	defer func() { teeMinimumRangeEnabled = old }()
	body := []byte{1, 1, 0x7f,
		0x20, 0, 0x41, 15, 0x71, 0x41, 2, 0x74, 0x22, 2, 0x28, 2, 0, 0x1a,
		0x20, 1, 0x04, 0x40, 0x20, 0, 0x21, 2, 0x0b,
		0x20, 2, 0x28, 2, 0, 0x0b}
	m := modMem(t, 1, []wasm.ValType{wasm.I32, wasm.I32}, []wasm.ValType{wasm.I32}, body)
	for _, enabled := range []bool{false, true} {
		teeMinimumRangeEnabled = enabled
		if _, err := runLoopLocalParamsAMD64(t, m, CompileOptions{}, 0xffffffff, 0); err != nil {
			t.Fatalf("enabled=%t valid path: %v", enabled, err)
		}
		_, err := runLoopLocalParamsAMD64(t, m, CompileOptions{}, 0xffffffff, 1)
		var trap *rt.TrapError
		if !errors.As(err, &trap) || trap.Code != rt.TrapLinMemOutOfBounds {
			t.Fatalf("enabled=%t: got %v, want memory trap", enabled, err)
		}
	}
}
