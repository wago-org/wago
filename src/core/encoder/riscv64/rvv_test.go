// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package riscv64

import (
	"encoding/binary"
	"testing"
)

func TestRVV10Encodings(t *testing.T) {
	tests := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		{
			name: "vsetvli t0, a0, e32, m1, ta, ma",
			emit: func(a *Asm) { a.Vsetvli(X5, X10, VType(SEW32, LMUL1, true, true)) },
			// vtypei = 0x80|0x40|0x10 = 0xd0; rs1=10; f3=7; rd=5; op=0x57
			want: 0x0d0572d7,
		},
		{
			name: "vsetvli a1, a2, e8, m4, ta, ma",
			emit: func(a *Asm) { a.Vsetvli(X11, X12, VType(SEW8, LMUL4, true, true)) },
			// vtypei = 0xc2; rs1=12; f3=7; rd=11; op=0x57
			want: 0x0c2675d7,
		},
		{
			name: "vle8.v v1, (a0)",
			emit: func(a *Asm) { a.Vle(V1, X10, 8) },
			// vm=1(bit25) | rs1=10 | width=0 | vd=1 | op=0x07
			want: 0x02050087,
		},
		{
			name: "vle32.v v4, (a1)",
			emit: func(a *Asm) { a.Vle(V4, X11, 32) },
			// vm=1 | rs1=11 | width=6 | vd=4 | op=0x07
			want: 0x0205e207,
		},
		{
			name: "vle64.v v8, (a2)",
			emit: func(a *Asm) { a.Vle(V8, X12, 64) },
			// vm=1 | rs1=12 | width=7 | vd=8 | op=0x07
			want: 0x02067407,
		},
		{
			name: "vse8.v v1, (a0)",
			emit: func(a *Asm) { a.Vse(V1, X10, 8) },
			want: 0x020500a7,
		},
		{
			name: "vse32.v v4, (a1)",
			emit: func(a *Asm) { a.Vse(V4, X11, 32) },
			want: 0x0205e227,
		},
		{
			name: "vse64.v v8, (a2)",
			emit: func(a *Asm) { a.Vse(V8, X12, 64) },
			want: 0x02067427,
		},
		{
			name: "vmv.v.x v2, a3",
			emit: func(a *Asm) { a.VmvVX(V2, X13) },
			// f6=0x17 | vm=1 | vs2=0 | rs1=13 | f3=4 | vd=2 | op=0x57
			want: 0x5e06c157,
		},
		{
			name: "vfmv.v.f v3, fa0",
			emit: func(a *Asm) { a.VfmvVF(V3, F10) },
			// f6=0x17 | vm=1 | vs2=0 | rs1=10 | f3=5 | vd=3 | op=0x57
			want: 0x5e0551d7,
		},
		{
			name: "vadd.vv v3, v1, v2",
			emit: func(a *Asm) { a.VaddVV(V3, V1, V2) },
			// f6=0x00 | vm=1 | vs2=1 | vs1=2 | f3=0 | vd=3 | op=0x57
			want: 0x021101d7,
		},
		{
			name: "vmul.vv v5, v1, v2",
			emit: func(a *Asm) { a.VmulVV(V5, V1, V2) },
			// f6=0x25 | vm=1 | vs2=1 | vs1=2 | f3=2 | vd=5 | op=0x57
			want: 0x961122d7,
		},
		{
			name: "vredsum.vs v0, v1, v0",
			emit: func(a *Asm) { a.VredsumVS(V0, V1, V0) },
			// f6=0x00 | vm=1 | vs2=1 | vs1=0 | f3=2 | vd=0 | op=0x57
			want: 0x02102057,
		},
		{
			name: "vmv.x.s a0, v0",
			emit: func(a *Asm) { a.VmvXS(X10, V0) },
			// f6=0x10 | vm=1 | vs2=0 | vs1=0 | f3=2 | rd=10 | op=0x57
			want: 0x42002557,
		},
		{
			name: "vfadd.vv v4, v1, v2",
			emit: func(a *Asm) { a.VfaddVV(V4, V1, V2) },
			// f6=0x00 | vm=1 | vs2=1 | vs1=2 | f3=1 | vd=4 | op=0x57
			want: 0x02111257,
		},
		{
			name: "vfmacc.vv v4, v1, v2",
			emit: func(a *Asm) { a.VfmaccVV(V4, V1, V2) },
			// f6=0x2c | vm=1 | vs2=2 | vs1=1 | f3=1 | vd=4 | op=0x57
			want: 0xb2209257,
		},
		{
			name: "vfredosum.vs v0, v1, v0",
			emit: func(a *Asm) { a.VfredosumVS(V0, V1, V0) },
			// f6=0x03 | vm=1 | vs2=1 | vs1=0 | f3=1 | vd=0 | op=0x57
			want: 0x0e101057,
		},
		{
			name: "vfmv.f.s fa0, v0",
			emit: func(a *Asm) { a.VfmvFS(F10, V0) },
			// f6=0x10 | vm=1 | vs2=0 | vs1=0 | f3=1 | fd=10 | op=0x57
			want: 0x42001557,
		},
	}
	for _, tc := range tests {
		var a Asm
		tc.emit(&a)
		if a.Err() != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, a.Err())
		}
		if len(a.B) != 4 {
			t.Fatalf("%s: len=%d, want 4", tc.name, len(a.B))
		}
		got := binary.LittleEndian.Uint32(a.B)
		if got != tc.want {
			t.Errorf("%s: got 0x%08x, want 0x%08x", tc.name, got, tc.want)
		}
	}
}

func TestRVV10Errors(t *testing.T) {
	var a Asm
	a.Vsetvli(X5, X10, 0x800)
	if a.Err() == nil {
		t.Fatal("expected error for out-of-range vtypei")
	}
	var b Asm
	b.Vle(V0, X10, 24)
	if b.Err() == nil {
		t.Fatal("expected error for unsupported RVV element width")
	}
	var c Asm
	c.VaddVV(VReg(32), V0, V1)
	if c.Err() == nil {
		t.Fatal("expected error for vreg > 31")
	}
}
