// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((linux || darwin || windows) && (amd64 || arm64)) || (linux && riscv64 && !tinygo && !wago_target_tinygo)

package runtime

import (
	"errors"
	"testing"
	"unsafe"

	"github.com/wago-org/wago/internal/runtimebridge"
)

// Regression test for [SNAPSHOT-2] / [DYN2-1] / [DYN3-3]:
// ApplyCoWBacking must use PageSizeLog2() instead of hardcoded 65536 and round
// snapBytes up to OS pageSize when re-guarding tail on guarded memories.
func TestApplyCoWBackingCustomPageSize(t *testing.T) {
	src := make([]byte, 100)
	for i := range src {
		src[i] = byte(i + 1)
	}
	backing, err := NewCoWMemoryBacking(src, 200)
	if err != nil {
		t.Fatalf("NewCoWMemoryBacking: %v", err)
	}
	defer backing.Close()

	j, err := NewJobMemoryGrowableWithPageSize(100, 200, 0)
	if err != nil {
		t.Fatalf("NewJobMemoryGrowableWithPageSize: %v", err)
	}
	defer j.Close()

	if err := j.ApplyCoWBacking(backing); err != nil {
		t.Fatalf("ApplyCoWBacking: %v", err)
	}
	if got := j.CurrentPages(); got != 100 {
		t.Fatalf("CurrentPages() = %d, want 100", got)
	}
	if got := j.getU32(offLinMemWasmSize); got != 100 {
		t.Fatalf("offLinMemWasmSize = %d, want 100", got)
	}
}

// Regression test for [RT2-3,4]: ConsumePreparedIntTrap must not wipe TrapInterrupted.
func TestConsumePreparedIntTrapPreservesInterrupted(t *testing.T) {
	trap := make([]byte, TrapBufferBytes)
	storeTrap(trap, uint32(TrapInterrupted))
	err := ConsumePreparedIntTrap(trap)
	if err == nil {
		t.Fatalf("expected error from ConsumePreparedIntTrap(TrapInterrupted)")
	}
	var te *TrapError
	if !errors.As(err, &te) || te.Code != TrapInterrupted {
		t.Fatalf("got err=%v, want TrapInterrupted", err)
	}
	if got := PreparedIntTrapCode(trap); got != TrapInterrupted {
		t.Fatalf("TrapInterrupted was wiped by ConsumePreparedIntTrap: got %v", got)
	}

	// Ordinary trap should still be cleared.
	storeTrap(trap, uint32(TrapLinMemOutOfBounds))
	err = ConsumePreparedIntTrap(trap)
	if !errors.As(err, &te) || te.Code != TrapLinMemOutOfBounds {
		t.Fatalf("got err=%v, want TrapLinMemOutOfBounds", err)
	}
	if got := PreparedIntTrapCode(trap); got != TrapNone {
		t.Fatalf("ordinary trap was not cleared: got %v", got)
	}
}

// Regression test for [RT-8] & [RT3-3]: interrupted trap buffer must short-circuit
// before entering native code, and CallView must reject integer modes on all arches.
func TestHostEntriesShortCircuitInterruptedAndCallViewModeCheck(t *testing.T) {
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	j, err := NewJobMemory(0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	trap := make([]byte, TrapBufferBytes)
	ctrl := make([]byte, ctrlFrameSize)
	access := runtimebridge.GrantHostScalarCall()

	p, err := e.PrepareHostScalarFixedCall(access, 0x1000, nil, j, trap, nil, ctrl, 1|1<<16)
	if err != nil {
		t.Fatalf("PrepareHostScalarFixedCall: %v", err)
	}
	storeTrap(trap, uint32(TrapInterrupted))

	var te *TrapError
	if err := p.Call(func(uintptr, uint32, []uint64, []uint64) { t.Fatal("host ran") }, func(uintptr, uint32, uint32, uint64, uint64) (uint64, bool) { return 0, false }); !errors.As(err, &te) || te.Code != TrapInterrupted {
		t.Fatalf("PreparedHostScalarCall.Call did not short-circuit TrapInterrupted: %v", err)
	}
	if err := p.CallFixed(func(uintptr, uint32, []uint64, []uint64) {}, func(uintptr, uint32, uint32, uint64, uint64) (uint64, bool) { return 0, false }, func(uint64, uint64) uint64 { t.Fatal("fixed ran"); return 0 }); !errors.As(err, &te) || te.Code != TrapInterrupted {
		t.Fatalf("PreparedHostScalarCall.CallFixed did not short-circuit TrapInterrupted: %v", err)
	}
	if err := p.EnableBoundedSegments(access); err != nil {
		t.Fatal(err)
	}
	ctxVal := uint64(1)
	if err := p.CallFixedContext(access, unsafe.Pointer(&ctxVal), func(unsafe.Pointer, uint64, uint64) uint64 { t.Fatal("ctx ran"); return 0 }, func(uint64, uint64) uint64 { t.Fatal("fallback ran"); return 0 }); !errors.As(err, &te) || te.Code != TrapInterrupted {
		t.Fatalf("CallFixedContext did not short-circuit TrapInterrupted: %v", err)
	}

	// [RT3-3]: PreparedScalarHost.CallView must reject integer scalar mode (mode==2)
	// and integer view mode (mode==3) on ARM64 as well as AMD64.
	if preparedScalarHostAvailable() {
		ps, err := e.PrepareScalarHost(access, make([]byte, 8), trap, make([]byte, 8), ctrl, 1|1<<16)
		if err != nil {
			t.Fatal(err)
		}
		if err := ps.DetachNumericContext(access, j); err != nil {
			t.Fatal(err)
		}
		if err := ps.EnableIntegerGuestContext(access); err == nil {
			if err := ps.CallView(1, 1, unsafe.Pointer(&ctxVal), func(unsafe.Pointer, []uint64, []uint64) { t.Fatal("CallView ran on mode==2") }); err == nil {
				t.Fatalf("CallView erroneously accepted integer scalar mode (mode==2)")
			}
		}
		pv, err := e.PrepareScalarHostView(access, make([]byte, 8), trap, make([]byte, 8), ctrl, 1|1<<16)
		if err != nil {
			t.Fatal(err)
		}
		if err := pv.DetachNumericContext(access, j); err != nil {
			t.Fatal(err)
		}
		if err := pv.EnableIntegerGuestContext(access); err == nil {
			if err := pv.CallView(1, 1, unsafe.Pointer(&ctxVal), func(unsafe.Pointer, []uint64, []uint64) { t.Fatal("CallView ran on mode==3") }); err == nil {
				t.Fatalf("CallView erroneously accepted integer view mode (mode==3)")
			}
		}
	}
}
