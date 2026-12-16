// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func TestCPUFeatureCatalogAndConfigValidation(t *testing.T) {
	all := CPUFeatureInfos()
	if len(all) == 0 {
		t.Fatal("CPUFeatureInfos returned empty catalog")
	}
	if len(CPUFeatureInfosForArch("amd64")) == 0 {
		t.Fatal("expected amd64 CPU feature families")
	}
	if len(CPUFeatureInfosForArch("arm64")) == 0 {
		t.Fatal("expected arm64 CPU feature families")
	}
	if info, ok := CPUFeatureInfoByName("avx2"); !ok || info.Arch != "amd64" {
		t.Fatalf("CPUFeatureInfoByName(avx2) = %+v, %v", info, ok)
	}
	if info, ok := CPUFeatureInfoByName("lse"); !ok || info.Arch != "arm64" {
		t.Fatalf("CPUFeatureInfoByName(lse) = %+v, %v", info, ok)
	}

	cfg := NewRuntimeConfig().WithCPUFeature("not-a-real-feature", true)
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unknown CPU feature family") {
		t.Fatalf("Validate unknown CPU feature = %v, want error", err)
	}

	base := NewRuntimeConfig().WithBaselineCPUFeatures()
	if !base.BaselineCPUFeatures() {
		t.Fatal("BaselineCPUFeatures() = false, want true")
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("Validate baseline config: %v", err)
	}
}

func TestBaselineCPUFeaturesCompileAndRun(t *testing.T) {
	// Simple module with bitcount + shift/xor ops that would otherwise use optional ISA instructions.
	var body []byte
	body = append(body, 0x20, 0x00) // local.get 0
	body = append(body, 0x69)       // i32.popcnt
	body = append(body, 0x20, 0x00) // local.get 0
	body = append(body, 0x67)       // i32.clz
	body = append(body, 0x6a)       // i32.add
	body = append(body, 0x20, 0x00) // local.get 0
	body = append(body, 0x68)       // i32.ctz
	body = append(body, 0x6a)       // i32.add
	body = append(body, 0x0b)       // end

	modBytes := encodeMinimalSingleFuncModule(t, []byte{0x7f}, []byte{0x7f}, body)

	rt := NewRuntime(WithRuntimeConfig(NewRuntimeConfig().WithBaselineCPUFeatures()))
	defer rt.Close()

	mod, err := rt.Compile(modBytes)
	if err != nil {
		t.Fatalf("Compile with baseline CPU features: %v", err)
	}
	defer mod.Close()

	compiled := mod.Compiled()
	if got := compiled.RequiredCPUFeatures(); got != "baseline" {
		t.Fatalf("RequiredCPUFeatures = %q, want baseline", got)
	}
	if compiled.RequiresBMI2() || compiled.RequiresAVX2() || compiled.RequiresAVX512() || compiled.RequiresARM64LSE() || compiled.RequiresARM64PMULL() {
		t.Fatalf("baseline module unexpectedly requires optional CPU features: %s", compiled.RequiredCPUFeatures())
	}

	inst, err := rt.Instantiate(context.Background(), mod)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close()

	res, err := inst.Invoke("f", 0x00F0_0008)
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	// popcnt(0x00F00008)=5, clz=8, ctz=3 -> 16
	if len(res) != 1 || uint32(res[0]) != 16 {
		t.Fatalf("Invoke(0x00F00008) = %v, want [16]", res)
	}
}

func TestValidateCompiledCPUFeaturesRejectsUnsupported(t *testing.T) {
	c := &Compiled{}
	switch runtime.GOARCH {
	case "amd64":
		host, ok := cachedAMD64CPUFeatures()
		if !ok {
			t.Skip("amd64 CPU detection unavailable")
		}
		// Pick an unknown/unsupported bit or AVX512 if unsupported on host.
		missing := shared.AMD64Features(1 << 30)
		if !host.Has(shared.AMD64AVX512) {
			missing = shared.AMD64AVX512
		}
		c.requiredAMD64Features = missing
		if err := validateCompiledCPUFeatures(c); err == nil {
			t.Fatal("expected validateCompiledCPUFeatures to reject unsupported amd64 feature")
		}
	case "arm64":
		c.requiredARM64Features = shared.ARM64Features(1 << 30)
		if err := validateCompiledCPUFeatures(c); err == nil {
			t.Fatal("expected validateCompiledCPUFeatures to reject unsupported arm64 feature")
		}
	default:
		t.Skip("only amd64 and arm64 validate optional CPU features")
	}
}

func encodeMinimalSingleFuncModule(t *testing.T, params, results []byte, body []byte) []byte {
	t.Helper()
	var out []byte
	out = append(out, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	// Type section (1)
	var typeSec []byte
	typeSec = append(typeSec, 1, 0x60, byte(len(params)))
	typeSec = append(typeSec, params...)
	typeSec = append(typeSec, byte(len(results)))
	typeSec = append(typeSec, results...)
	out = append(out, 1, byte(len(typeSec)))
	out = append(out, typeSec...)
	// Function section (3): 1 func of type 0
	out = append(out, 3, 2, 1, 0)
	// Export section (7): export "f" func 0
	out = append(out, 7, 5, 1, 1, 'f', 0x00, 0)
	// Code section (10): 1 body with 0 locals
	funcBody := append([]byte{0}, body...)
	codeSec := append([]byte{1, byte(len(funcBody))}, funcBody...)
	out = append(out, 10, byte(len(codeSec)))
	out = append(out, codeSec...)
	return out
}
