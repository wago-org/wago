// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func zeroScoreModule(count, locals int, body []byte) *wasm.Module {
	m := &wasm.Module{
		Types:     []wasm.RecType{{SubTypes: []wasm.SubType{{Comp: wasm.CompType{Kind: wasm.CompFunc}}}}},
		FuncTypes: make([]wasm.TypeIdx, count),
		Code:      make([]wasm.Func, count),
	}
	for i := range m.Code {
		m.Code[i] = wasm.Func{Locals: wasm.Locals{Runs: []wasm.LocalRun{{Count: uint32(locals), Type: wasm.I32}}}, BodyBytes: body}
	}
	return m
}

func TestSharedZeroLocalScoresSerialAndParallel(t *testing.T) {
	// The body total exceeds the parallel scan threshold, while each function
	// remains below the interval-region threshold.
	body := append(bytes.Repeat([]byte{0x01}, 39), 0x0b)
	m := zeroScoreModule(512, 32, body)
	policy := currentCodegenPolicy()
	if !parallelHintScanEligible(m, 0, 4) {
		t.Fatal("fixture must exercise parallel hint scanning")
	}
	serial, serialSidecar, serialGlobals, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	parallel, parallelSidecar, parallelGlobals, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(serial, parallel) || !reflect.DeepEqual(serialSidecar, parallelSidecar) || !reflect.DeepEqual(serialGlobals, parallelGlobals) {
		t.Fatal("serial and parallel shared-score summaries differ")
	}
	if got := cap(serialSidecar.localScore); got != 32 {
		t.Fatalf("score capacity = %d, want one 32-slot vector", got)
	}
	for i, h := range serial {
		if h.immediateFreeOps&transientSharedZeroScoreMask != 0 {
			t.Fatalf("function %d retained a transient storage marker", i)
		}
		view := serialSidecar.viewAt(h, i)
		if len(view.localScore) != 32 || view.localLastGet != nil {
			t.Fatalf("function %d: invalid score or last-get view", i)
		}
		for _, score := range view.localScore {
			if score != 0 {
				t.Fatalf("function %d: nonzero shared score", i)
			}
		}
	}
	// Different local counts may share the same zero backing, but each view
	// must retain the function's own length.
	m.Code[1].Locals.Runs[0].Count = 64
	hints, sidecar, _, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	if cap(sidecar.localScore) != 64 || len(sidecar.viewAt(hints[0], 0).localScore) != 32 || len(sidecar.viewAt(hints[1], 1).localScore) != 64 {
		t.Fatal("shared scores lost heterogeneous local counts")
	}
}

func TestSharedZeroLocalScoresMixedAndFallback(t *testing.T) {
	cases := []struct {
		name string
		body []byte
		want uint32
	}{
		{"local-read", []byte{0x20, 0x00, 0x1a, 0x0b}, 1},
		// The signed immediate contains 0x20. This is a conservative false
		// positive, not a decoded local.get, and gets its own dense vector.
		{"immediate-byte", []byte{0x41, 0x20, 0x1a, 0x0b}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := zeroScoreModule(512, 32, []byte{0x0b})
			m.Code[len(m.Code)-1].BodyBytes = tc.body
			hints, sidecar, _, err := computeModuleHints(m, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(sidecar.localScore) != 64 || hints[0].localStart != 0 || hints[511].localStart != 32 {
				t.Fatal("mixed module did not keep its dense vector separate")
			}
			if got := sidecar.viewAt(hints[511], 511).localScore[0]; got != tc.want {
				t.Fatalf("dense local score = %d, want %d", got, tc.want)
			}
		})
	}
	m := zeroScoreModule(512, 16, append(bytes.Repeat([]byte{0x01}, 128), 0x0b))
	hints := make([]funcHints, len(m.Code))
	for i := range hints {
		hints[i].localCount = 16
	}
	shared, saved := sharedZeroLocalScoreCount(m, hints, len(hints)*16, 0)
	if shared != 16 || saved == 0 || hints[507].immediateFreeOps&transientSharedZeroScoreMask == 0 || hints[508].immediateFreeOps&transientSharedZeroScoreMask != 0 {
		t.Fatal("bounded byte proof did not leave the suffix dense")
	}
	if _, saved := sharedZeroLocalScoreCount(m, make([]funcHints, len(hints)), len(hints)*16, 1); saved != 0 {
		t.Fatal("interval-region storage selected shared scores")
	}
	// One eligible function does not save enough to justify shared storage.
	read := []byte{0x20, 0, 0x1a, 0x0b}
	tooFew := zeroScoreModule(512, 16, read)
	tooFew.Code[0].BodyBytes = []byte{0x0b}
	tooFewHints := make([]funcHints, len(tooFew.Code))
	for i := range tooFewHints {
		tooFewHints[i].localCount = 16
	}
	if shared, saved := sharedZeroLocalScoreCount(tooFew, tooFewHints, 512*16, 0); shared != 0 || saved != 0 || tooFewHints[0].immediateFreeOps&transientSharedZeroScoreMask != 0 {
		t.Fatal("insufficient savings left a transient shared-score marker")
	}
}

func TestSharedZeroLocalScoresParallelMixed(t *testing.T) {
	plain := append(bytes.Repeat([]byte{0x01}, 39), 0x0b)
	read := append(bytes.Repeat([]byte{0x01}, 36), 0x20, 0, 0x1a, 0x0b)
	m := zeroScoreModule(512, 32, plain)
	// A call-bearing function may still share zero local scores. Its callee
	// reference summary must survive the transient storage marker.
	m.Code[100].BodyBytes = append(bytes.Repeat([]byte{0x01}, 37), 0x10, 0, 0x0b)
	for i := 256; i < len(m.Code); i++ {
		m.Code[i].BodyBytes = read
	}
	policy := currentCodegenPolicy()
	serial, serialSidecar, _, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	parallel, parallelSidecar, _, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(serial, parallel) || !reflect.DeepEqual(serialSidecar, parallelSidecar) {
		t.Fatal("mixed serial and parallel hints differ")
	}
	if len(serialSidecar.localScore) != 32+256*32 || serialSidecar.viewAt(serial[0], 0).localScore[0] != 0 || serialSidecar.viewAt(serial[511], 511).localScore[0] != 1 {
		t.Fatal("mixed shared and dense score vectors are incorrect")
	}
	if !serial[100].flags.has(hintHasCall) || serial[0].inlineCallSites != 1 {
		t.Fatal("shared-score call lost its caller or callee hint")
	}
}

func TestSharedZeroLocalScoresLateEHCompaction(t *testing.T) {
	if buildfeatures.ExceptionHandling == 0 {
		t.Skip("exception handling is disabled")
	}
	body := append(bytes.Repeat([]byte{0x01}, 39), 0x0b)
	m := zeroScoreModule(512, 32, body)
	// The hint scanner accepts a throw_ref shape directly; validation of the
	// operand is outside this storage test. It discovers EH after allocation.
	m.Code[511].BodyBytes = []byte{0x0a, 0x0b}
	policy := currentCodegenPolicy()
	hints, sidecar, _, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 1, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !hints[0].flags.has(hintModuleEH) || len(sidecar.localScore) != 512*32 || hints[511].localStart != 511*32 {
		t.Fatal("late EH discovery did not restore dense score layout")
	}
	parallel, parallelSidecar, _, err := computeModuleHintsWithWorkersPolicy(m, 0, 0, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hints, parallel) || !reflect.DeepEqual(sidecar, parallelSidecar) {
		t.Fatal("late EH discovery differs between serial and parallel hints")
	}
}
