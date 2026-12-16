// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package wago

import (
	"context"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func TestARM64PMULLFeatureToggle(t *testing.T) {
	// 64-bit 6-stage XOR-prefix-sum chain: x ^= x<<1; x ^= x<<2; ... x ^= x<<32.
	// With PMULL enabled on a supporting CPU, RailIR lowers this to PMULL and
	// marks RequiresARM64PMULL. With cpu.pmull=false (or baseline), it stays
	// on baseline shifts/XORs and RequiresARM64PMULL is false.
	var body []byte
	for _, shift := range []byte{1, 2, 4, 8, 16, 32} {
		body = append(body,
			0x20, 0x00, // local.get 0
			0x20, 0x00, // local.get 0
			0x42, shift, // i64.const shift
			0x86,       // i64.shl
			0x85,       // i64.xor
			0x21, 0x00, // local.set 0
		)
	}
	body = append(body, 0x20, 0x00, 0x0b) // local.get 0; end

	modBytes := encodeMinimalSingleFuncModule(t, []byte{0x7e}, []byte{0x7e}, body)

	runWith := func(cfg *RuntimeConfig) (uint64, bool) {
		rt := NewRuntime(WithRuntimeConfig(cfg))
		defer rt.Close()
		mod, err := rt.Compile(modBytes)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		defer mod.Close()
		reqPMULL := mod.Compiled().RequiresARM64PMULL()
		inst, err := rt.Instantiate(context.Background(), mod)
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		defer inst.Close()
		res, err := inst.Invoke("f", 0x0123456789abcdef)
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		return res[0], reqPMULL
	}

	gotDisabled, reqDisabled := runWith(NewRuntimeConfig().WithCPUFeature("pmull", false))
	if reqDisabled {
		t.Fatal("RequiresARM64PMULL() = true when pmull is disabled")
	}

	gotBaseline, reqBaseline := runWith(NewRuntimeConfig().WithBaselineCPUFeatures())
	if reqBaseline {
		t.Fatal("RequiresARM64PMULL() = true in baseline mode")
	}
	if gotBaseline != gotDisabled {
		t.Fatalf("baseline result %#x != disabled result %#x", gotBaseline, gotDisabled)
	}

	gotDefault, _ := runWith(NewRuntimeConfig())
	if gotDefault != gotDisabled {
		t.Fatalf("default result %#x != disabled result %#x", gotDefault, gotDisabled)
	}
	if !shared.ARM64SupportsPMULL() {
		// On hosts without PMULL, default must never mark PMULL required.
		if _, req := runWith(NewRuntimeConfig().WithCPUFeature("pmull", true)); req {
			t.Fatal("PMULL enabled on host that does not support PMULL")
		}
	}
}
