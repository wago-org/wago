// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && linux

package arm64

import (
	"syscall"
	"testing"
)

func TestCanonicalRewindReleasesDeadMappedPages(t *testing.T) {
	arena := newOperandArena()
	if arena == nil {
		t.Fatal("could not map operand arena")
	}
	defer arena.close()

	var s stack
	s.initWithArena(16, arena)
	f := fn{s: &s}
	for i := 0; i < 8192; i++ {
		s.pushValue(storage{kind: stConst, typ: mtI32, cval: int64(i)})
	}
	f.setDepthTypesWithGCRoots([]machineType{mtV128, mtI64}, []bool{false, true})
	page := syscall.Getpagesize()
	retired := (s.activeOperandMappingEnd() & -page) - 1
	if retired < page {
		t.Fatal("expected complete dead pages after the first page")
	}
	arena.mapping[retired] = 0x81
	f.rewindCanonicalOperands()

	first := s.node(s.head.next)
	second := s.node(first.next)
	if first.st.typ != mtV128 || first.st.slot != 0 ||
		second.st.typ != mtI64 || second.st.slot != 2 || !second.st.hasGCRoot() ||
		second.next != sentinelNodeID {
		t.Fatalf("mapped rewind lost canonical values: first=%+v second=%+v", first.st, second.st)
	}
	if arena.mapping[retired] != 0 {
		t.Fatal("read back old contents from a retired operand page")
	}
}
