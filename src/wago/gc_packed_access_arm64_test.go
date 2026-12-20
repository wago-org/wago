// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !windows

package wago

import (
	"os"
	"path/filepath"
	"testing"
)

func TestARM64PackedAndReferenceArrayAccess(t *testing.T) {
	t.Setenv("WAGO_GC_PROFILE", "")
	wasmBytes, err := os.ReadFile(filepath.Join("..", "..", "tests", "corpus", "wasmgc", "bench", "packed_access.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	compiled, inst := reviewInstantiate(t, wasmBytes, GCProfileThroughput,
		CoreFeatureGC|CoreFeatureReferenceTypes|CoreFeatureTypedFunctionReferences)
	defer compiled.Close()
	defer inst.Close()

	for _, tc := range []struct {
		name string
		want uint32
	}{
		{"signed8", ^uint32(0)},
		{"unsigned8", 255},
		{"signed16", ^uint32(32767)},
		{"unsigned16", 32768},
		{"set8", 173},
		{"set16", 4660},
		{"reference", 37},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 2; i++ {
				got, err := inst.Invoke(tc.name)
				if err != nil || len(got) != 1 || uint32(got[0]) != tc.want {
					t.Fatalf("call %d: got %v, err %v; want %d", i, got, err, tc.want)
				}
			}
		})
	}
	if _, err := inst.Invoke("bounds"); err == nil {
		t.Fatal("out-of-bounds packed array read did not trap")
	}
	got, err := inst.Invoke("reference")
	if err != nil || len(got) != 1 || uint32(got[0]) != 37 {
		t.Fatalf("call after bounds trap: got %v, err %v", got, err)
	}
}
