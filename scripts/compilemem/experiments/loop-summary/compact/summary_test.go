// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package loopsummary

import (
	"testing"
	"unsafe"
)

func TestCompactSummaryNestedAndConservative(t *testing.T) {
	if size := unsafe.Sizeof(Summary{}); size != 16 {
		t.Fatalf("record uses %d bytes, want 16", size)
	}
	var builder Builder
	builder.Begin(10)
	builder.WriteLocal(1)
	builder.Begin(20)
	builder.WriteLocal(3)
	builder.AddConstant(Constant{Value: -27, Type: 1})
	builder.End()
	builder.WriteLocal(5)
	builder.End()
	summaries := builder.Summaries()
	if len(summaries) != 2 || summaries[0].Locals != 1<<1|1<<3|1<<5 || summaries[1].Locals != 1<<3 {
		t.Fatalf("incorrect nested local masks: %+v", summaries)
	}
	for _, summary := range summaries {
		if !summary.Complete() || !summary.MayContain(-27, 1) {
			t.Fatalf("lost constant or complete flag: %+v", summary)
		}
	}
	builder.Reset()
	builder.Begin(30)
	builder.WriteLocal(64)
	builder.End()
	if builder.Summaries()[0].Complete() {
		t.Fatal("out-of-range local did not force fallback")
	}
	builder.Reset()
	builder.Begin(40)
	builder.Begin(50)
	builder.Unsupported()
	builder.End()
	builder.End()
	for _, summary := range builder.Summaries() {
		if summary.Complete() {
			t.Fatal("unsupported nested instruction did not invalidate parent")
		}
	}
}

func TestCompactSummaryOverflowFallsBack(t *testing.T) {
	var builder Builder
	for i := 0; i <= maxDepth; i++ {
		builder.Begin(uint32(i))
	}
	for i := 0; i <= maxDepth; i++ {
		builder.End()
	}
	for _, summary := range builder.Summaries() {
		if summary.Complete() {
			t.Fatal("nesting overflow retained an enclosing summary")
		}
	}
}
