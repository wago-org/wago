// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (arm64 || amd64) && !windows

package wago

import (
	"os"
	"testing"
)

// TestGCFloatArrayAccess checks f32 and f64 array.get and array.set, in and
// outside loops, and that an index is checked again once it may have changed.
func TestGCFloatArrayAccess(t *testing.T) {
	// Built from the .wat file of the same name.
	wasm, err := os.ReadFile("../../tests/fixtures/wasm/gc-float-array-access.wasm")
	if err != nil {
		t.Fatal(err)
	}
	features := CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences
	cases := []struct {
		name string
		args []uint64
		want float64
		trap bool
	}{
		{"loop", []uint64{100, 100}, 14950, false},
		{"loop", []uint64{100, 0}, 0, false},
		{"loop", []uint64{100, 101}, 0, true},
		{"direct", []uint64{8, 7}, 9.5, false},
		{"direct", []uint64{8, 8}, 0, true},
		{"direct", []uint64{8, 0xffffffff}, 0, true},
		{"moved-get", []uint64{4, 3}, 6, false},
		{"moved-get", []uint64{4, 4}, 0, true},
		{"moved-set", []uint64{4, 3}, 6, false},
		{"moved-set", []uint64{4, 4}, 0, true},
		{"one-arm", []uint64{4, 3, 1}, 6, false},
		{"one-arm", []uint64{4, 3, 0}, 3, false},
		{"one-arm", []uint64{4, 4, 0}, 0, true},
		{"skipped", []uint64{4, 3, 0}, 6, false},
		{"skipped", []uint64{4, 3, 1}, 3, false},
		{"skipped", []uint64{4, 4, 1}, 0, true},
		{"other-arm", []uint64{4, 3, 0}, 3, false},
		{"other-arm", []uint64{4, 4, 0}, 0, true},
	}
	for _, prof := range reviewTestProfiles() {
		t.Run(prof.name, func(t *testing.T) {
			c, inst := reviewInstantiate(t, wasm, prof.profile, features)
			defer c.Close()
			defer inst.Close()
			for _, kind := range []string{"f32-", "f64-"} {
				for _, tc := range cases {
					name := kind + tc.name
					got, err := inst.Invoke(name, tc.args...)
					if tc.trap {
						if err == nil {
							t.Errorf("%s%v = %v, want a trap", name, tc.args, AsF64(got[0]))
						}
						continue
					}
					if err != nil {
						t.Errorf("%s%v: %v", name, tc.args, err)
					} else if AsF64(got[0]) != tc.want {
						t.Errorf("%s%v = %v, want %v", name, tc.args, AsF64(got[0]), tc.want)
					}
				}
			}
		})
	}
}

func BenchmarkGCFloatArrayLoop(b *testing.B) {
	wasm, err := os.ReadFile("../../tests/fixtures/wasm/gc-float-array-access.wasm")
	if err != nil {
		b.Fatal(err)
	}
	features := CoreFeatureGC | CoreFeatureReferenceTypes | CoreFeatureTypedFunctionReferences
	c, err := Compile(NewRuntimeConfig().WithFeatures(features), wasm)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	inst, err := Instantiate(c, InstantiateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer inst.Close()
	for _, name := range []string{"f32-loop", "f64-loop"} {
		b.Run(name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := inst.Invoke(name, 100000, 100000); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
