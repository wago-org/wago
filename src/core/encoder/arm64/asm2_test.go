package arm64

import "testing"

// Goldens from clang --target=aarch64-linux-gnu + llvm-objdump for the integer
// data-processing port batch (asm2.go).
func TestPortIntEncodings(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		{"add x0,x1,x2,lsl#3", func(a *Asm) { a.AddShifted(X0, X1, X2, 3, false) }, 0x8b020c20},
		{"add x0,x1,x2,lsr#7", func(a *Asm) { a.AddShiftedReg(X0, X1, X2, RegShiftLSR, 7, false) }, 0x8b421c20},
		{"sub w3,w4,w5,asr#11", func(a *Asm) { a.SubShiftedReg(X3, X4, X5, RegShiftASR, 11, true) }, 0x4b852c83},
		{"and x6,x7,x8,ror#13", func(a *Asm) { a.AndShiftedReg(X6, X7, X8, RegShiftROR, 13, false) }, 0x8ac834e6},
		{"orr w9,w10,w11,lsl#17", func(a *Asm) { a.OrrShiftedReg(X9, X10, X11, RegShiftLSL, 17, true) }, 0x2a0b4549},
		{"eor x12,x13,x14,lsr#29", func(a *Asm) { a.EorShiftedReg(X12, X13, X14, RegShiftLSR, 29, false) }, 0xca4e75ac},
		{"add x0,x1,w2,uxtw", func(a *Asm) { a.AddExtUXTW(X0, X1, X2) }, 0x8b224020},
		{"add x0,x1,w2,sxtw", func(a *Asm) { a.AddExtSXTW(X0, X1, X2) }, 0x8b22c020},
		{"sub x0,x1,w2,uxtw", func(a *Asm) { a.SubExtUXTW(X0, X1, X2) }, 0xcb224020},
		{"sub x0,x1,w2,sxtw", func(a *Asm) { a.SubExtSXTW(X0, X1, X2) }, 0xcb22c020},
		{"cmp x1,w2,uxtw", func(a *Asm) { a.CmpExtUXTW(X1, X2) }, 0xeb22403f},
		{"sbfx w0,w1,#8,#20", func(a *Asm) { a.Sbfx(X0, X1, 8, 20, true) }, 0x13086c20},
		{"sbfx x0,x1,#8,#20", func(a *Asm) { a.Sbfx(X0, X1, 8, 20, false) }, 0x93486c20},
		{"add x0,x1,w2,uxtw#2", func(a *Asm) { a.AddExtUXTWShift(X0, X1, X2, 2) }, 0x8b224820},
		{"add x0,x1,w2,uxtw#4", func(a *Asm) { a.AddExtUXTWShift(X0, X1, X2, 4) }, 0x8b225020},
		{"add x17,x16,w9,uxtw#2", func(a *Asm) { a.AddExtUXTWShift(X17, X16, X9, 2) }, 0x8b294a11},
		{"add x25,x25,w19,uxtw", func(a *Asm) { a.AddExtUXTW(X25, X25, X19) }, 0x8b334339},
		{"cmp x0,w0,sxtw", func(a *Asm) { a.CmpExtSXTW(X0, X0) }, 0xeb20c01f},
		{"cmp x10,w10,sxtw", func(a *Asm) { a.CmpExtSXTW(X10, X10) }, 0xeb2ac15f},
		{"adds w0,w1,w2", func(a *Asm) { a.Adds32(X0, X1, X2) }, 0x2b020020},
		{"sxtw x0,w1", func(a *Asm) { a.Sxtw(X0, X1) }, 0x93407c20},
		{"sxtb w0,w1", func(a *Asm) { a.Sxtb(X0, X1, true) }, 0x13001c20},
		{"sxtb x0,w1", func(a *Asm) { a.Sxtb(X0, X1, false) }, 0x93401c20},
		{"sxth w0,w1", func(a *Asm) { a.Sxth(X0, X1, true) }, 0x13003c20},
		{"sxth x0,w1", func(a *Asm) { a.Sxth(X0, X1, false) }, 0x93403c20},
		{"lsl w5,w6,#5", func(a *Asm) { a.LslImm(X5, X6, 5, true) }, 0x531b68c5},
		{"lsl x5,x6,#5", func(a *Asm) { a.LslImm(X5, X6, 5, false) }, 0xd37be8c5},
		{"lsr w5,w6,#5", func(a *Asm) { a.LsrImm(X5, X6, 5, true) }, 0x53057cc5},
		{"lsr x5,x6,#5", func(a *Asm) { a.LsrImm(X5, X6, 5, false) }, 0xd345fcc5},
		{"lsr x1,x9,#32", func(a *Asm) { a.LsrImm(X1, X9, 32, false) }, 0xd360fd21},
		{"bfi x9,x1,#32,#32", func(a *Asm) { a.Bfi64(X9, X1, 32, 32) }, 0xb3607c29},
		{"bfi x9,x1,#0,#32", func(a *Asm) { a.Bfi64(X9, X1, 0, 32) }, 0xb3407c29},
		{"asr w5,w6,#5", func(a *Asm) { a.AsrImm(X5, X6, 5, true) }, 0x13057cc5},
		{"asr x5,x6,#5", func(a *Asm) { a.AsrImm(X5, X6, 5, false) }, 0x9345fcc5},
		{"ror w5,w6,#5", func(a *Asm) { a.RorImm(X5, X6, 5, true) }, 0x138614c5},
		{"ror x5,x6,#5", func(a *Asm) { a.RorImm(X5, X6, 5, false) }, 0x93c614c5},
		{"ror w0,w1,w2", func(a *Asm) { a.Rorv32(X0, X1, X2) }, 0x1ac22c20},
		{"ror x0,x1,x2", func(a *Asm) { a.Rorv64(X0, X1, X2) }, 0x9ac22c20},
		{"clz w0,w1", func(a *Asm) { a.Clz(X0, X1, true) }, 0x5ac01020},
		{"clz x0,x1", func(a *Asm) { a.Clz(X0, X1, false) }, 0xdac01020},
		{"rbit w0,w1", func(a *Asm) { a.Rbit(X0, X1, true) }, 0x5ac00020},
		{"rbit x0,x1", func(a *Asm) { a.Rbit(X0, X1, false) }, 0xdac00020},
		{"sdiv w0,w1,w2", func(a *Asm) { a.Sdiv32(X0, X1, X2) }, 0x1ac20c20},
		{"sdiv x0,x1,x2", func(a *Asm) { a.Sdiv64(X0, X1, X2) }, 0x9ac20c20},
		{"udiv w0,w1,w2", func(a *Asm) { a.Udiv32(X0, X1, X2) }, 0x1ac20820},
		{"udiv x0,x1,x2", func(a *Asm) { a.Udiv64(X0, X1, X2) }, 0x9ac20820},
		{"msub w0,w1,w2,w3", func(a *Asm) { a.Msub32(X0, X1, X2, X3) }, 0x1b028c20},
		{"msub x0,x1,x2,x3", func(a *Asm) { a.Msub64(X0, X1, X2, X3) }, 0x9b028c20},
		{"cmn w1,#5", func(a *Asm) { a.CmnImm32(X1, 5) }, 0x3100143f},
		{"cmn x1,#5", func(a *Asm) { a.CmnImm64(X1, 5) }, 0xb100143f},
		{"cmp x17,x16,asr#63", func(a *Asm) { a.CmpShiftedReg(X17, X16, RegShiftASR, 63, false) }, 0xeb90fe3f},
		{"smulh x0,x1,x2", func(a *Asm) { a.Smulh(X0, X1, X2) }, 0x9b427c20},
		{"umulh x0,x1,x2", func(a *Asm) { a.Umulh(X0, X1, X2) }, 0x9bc27c20},
		{"smull x0,w1,w2", func(a *Asm) { a.Smull(X0, X1, X2) }, 0x9b227c20},
		{"umull x0,w1,w2", func(a *Asm) { a.Umull(X0, X1, X2) }, 0x9ba27c20},
		{"smaddl x0,w1,w2,x3", func(a *Asm) { a.Smaddl(X0, X1, X2, X3) }, 0x9b220c20},
		{"umaddl x0,w1,w2,x3", func(a *Asm) { a.Umaddl(X0, X1, X2, X3) }, 0x9ba20c20},
		{"uadalp v0.2d,v1.4s", func(a *Asm) { a.NeonUadalpDfromS(0, 1) }, 0x6ea06820},
		{"uadalp v31.2d,v30.4s", func(a *Asm) { a.NeonUadalpDfromS(31, 30) }, 0x6ea06bdf},
		{"ldp q16,q17,[x10]", func(a *Asm) { a.LdpQ(X16, X17, X10, 0) }, 0xad404550},
		{"stp q16,q17,[x9]", func(a *Asm) { a.StpQ(X16, X17, X9, 0) }, 0xad004530},
		{"ldp q18,q19,[x10,#32]", func(a *Asm) { a.LdpQ(X18, X19, X10, 32) }, 0xad414d52},
		{"stp q18,q19,[x9,#32]", func(a *Asm) { a.StpQ(X18, X19, X9, 32) }, 0xad014d32},
		{"ldnp q0,q1,[x1]", func(a *Asm) { a.LdnpQ(0, 1, X1, 0) }, 0xac400420},
		{"ldnp q15,q31,[x1,#32]", func(a *Asm) { a.LdnpQ(15, 31, X1, 32) }, 0xac417c2f},
		{"stnp q0,q1,[x0]", func(a *Asm) { a.StnpQ(0, 1, X0, 0) }, 0xac000400},
		{"stnp q15,q31,[x0,#32]", func(a *Asm) { a.StnpQ(15, 31, X0, 32) }, 0xac017c0f},
		{"ldr q3,[x26,w9,uxtw]", func(a *Asm) { a.LdrQIdxUXTW(3, X26, X9) }, 0x3ce94b43},
		{"ldr q3,[x26,w9,uxtw#4]", func(a *Asm) { a.LdrQIdxUXTWScaled(3, X26, X9) }, 0x3ce95b43},
		{"str q3,[x26,w9,uxtw]", func(a *Asm) { a.StrQIdxUXTW(3, X26, X9) }, 0x3ca94b43},
		{"str q3,[x26,w9,uxtw#4]", func(a *Asm) { a.StrQIdxUXTWScaled(3, X26, X9) }, 0x3ca95b43},
		{"addp v3.16b,v4.16b,v5.16b", func(a *Asm) { a.NeonAddpB(3, 4, 5) }, 0x4e25bc83},
		{"addp v3.8h,v4.8h,v5.8h", func(a *Asm) { a.NeonAddpH(3, 4, 5) }, 0x4e65bc83},
		{"umaxp v15.4s,v4.4s,v4.4s", func(a *Asm) { a.NeonUmaxpS(15, 4, 4) }, 0x6ea4a48f},
		{"pmull v31.1q,v31.1d,v15.1d", func(a *Asm) { a.NeonPmull1Q(31, 31, 15) }, 0x0eefe3ff},
		{"cmeq v3.16b,v4.16b,#0", func(a *Asm) { a.NeonCmeqZero(3, 4, 1) }, 0x4e209883},
		{"cmeq v3.8h,v4.8h,#0", func(a *Asm) { a.NeonCmeqZero(3, 4, 2) }, 0x4e609883},
		{"cmeq v3.4s,v4.4s,#0", func(a *Asm) { a.NeonCmeqZero(3, 4, 4) }, 0x4ea09883},
		{"cmeq v3.2d,v4.2d,#0", func(a *Asm) { a.NeonCmeqZero(3, 4, 8) }, 0x4ee09883},
		{"movi v3.8h,#0x22", func(a *Asm) { a.NeonMoviH(3, 0x22, false) }, 0x4f018443},
		{"movi v3.8h,#0xd8,lsl#8", func(a *Asm) { a.NeonMoviH(3, 0xd8, true) }, 0x4f06a703},
		{"mvni v3.8h,#0x20", func(a *Asm) { a.NeonMvniH(3, 0x20, false) }, 0x6f018403},
		{"mvni v3.8h,#0x1f,lsl#8", func(a *Asm) { a.NeonMvniH(3, 0x1f, true) }, 0x6f00a7e3},
		{"extr w0,w1,w2,#16", func(a *Asm) { a.Extr(X0, X1, X2, 16, true) }, 0x13824020},
		{"extr x0,x1,x2,#16", func(a *Asm) { a.Extr(X0, X1, X2, 16, false) }, 0x93c24020},
		{"ldr q3,#16", func(a *Asm) { at := a.LdrLiteralQ(3); a.PatchLiteral19(at, at+16) }, 0x9c000083},
		{"csel w0,w1,w2,eq", func(a *Asm) { a.Csel32(X0, X1, X2, CondEQ) }, 0x1a820020},
		{"bics xzr,x1,x2", func(a *Asm) { a.TstNotReg(X1, X2, false) }, 0xea22003f},
		{"bics wzr,w1,w2", func(a *Asm) { a.TstNotReg(X1, X2, true) }, 0x6a22003f},
		{"tst x1,x2", func(a *Asm) { a.TstReg(X1, X2, false) }, 0xea02003f},
		{"tst w1,w2", func(a *Asm) { a.TstReg(X1, X2, true) }, 0x6a02003f},
		{"tst x1,#0x8080808080808080", func(a *Asm) {
			if !a.TstImm64(X1, 0x8080808080808080) {
				t.Fatal("packed high-bit mask not encodable")
			}
		}, 0xf201c03f},
		// 32-bit logical immediate (and w0,w1,#0xff)
		{"and w0,w1,#0xff", func(a *Asm) {
			if !a.AndImm32(X0, X1, 0xff) {
				t.Fatal("0xff not encodable (32-bit)")
			}
		}, 0x12001c20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var a Asm
			c.emit(&a)
			if got := word(&a); got != c.want {
				t.Errorf("%s: got %#08x, want %#08x", c.name, got, c.want)
			}
		})
	}
}

func TestLogicalImmediatePredicates(t *testing.T) {
	for _, tc := range []struct {
		name string
		v32  uint32
		v64  uint64
		ok32 bool
		ok64 bool
	}{
		{name: "byte-mask", v32: 0x00ff00ff, v64: 0x00ff00ff00ff00ff, ok32: true, ok64: true},
		{name: "high-bits", v32: 0x80000000, v64: 0x8000000000000000, ok32: true, ok64: true},
		{name: "irregular", v32: 0x12345678, v64: 0x123456789abcdef0},
		{name: "zero", v32: 0, v64: 0},
		{name: "ones", v32: ^uint32(0), v64: ^uint64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LogicalImmediate32(tc.v32); got != tc.ok32 {
				t.Fatalf("LogicalImmediate32(%#x) = %v, want %v", tc.v32, got, tc.ok32)
			}
			if got := LogicalImmediate64(tc.v64); got != tc.ok64 {
				t.Fatalf("LogicalImmediate64(%#x) = %v, want %v", tc.v64, got, tc.ok64)
			}
		})
	}
}

func TestAdjacentIndexedBaseReuse(t *testing.T) {
	var a Asm
	a.DenseIdxDisp = true
	a.ReuseIndexedBase = true
	a.LoadIdx(X0, X26, X22, 4, 4, false, false)
	a.StoreIdx(X26, X22, X1, 8, 4)
	if got := len(a.B); got != 12 {
		t.Fatalf("reused sequence = %d bytes, want 12", got)
	}
	if a.IndexedBaseReuses != 1 {
		t.Fatalf("indexed base reuses = %d, want 1", a.IndexedBaseReuses)
	}

	var overwrite Asm
	overwrite.DenseIdxDisp = true
	overwrite.ReuseIndexedBase = true
	overwrite.LoadIdx(X22, X26, X22, 4, 4, false, false)
	overwrite.StoreIdx(X26, X22, X1, 8, 4)
	if got := len(overwrite.B); got != 16 || overwrite.IndexedBaseReuses != 0 {
		t.Fatalf("address-input overwrite = %d bytes/%d reuses, want 16/0", got, overwrite.IndexedBaseReuses)
	}

	var disabled Asm
	disabled.DenseIdxDisp = true
	disabled.LoadIdx(X0, X26, X22, 4, 4, false, false)
	disabled.StoreIdx(X26, X22, X1, 8, 4)
	if got := len(disabled.B); got != 16 || disabled.IndexedBaseReuses != 0 {
		t.Fatalf("disabled reuse = %d bytes/%d hits, want 16/0", got, disabled.IndexedBaseReuses)
	}
}

func TestCanonicalIndexedBaseReuseAcrossAccumulator(t *testing.T) {
	var a Asm
	a.DenseIdxDisp = true
	a.ReuseIndexedBase = true
	a.MovReg32(X22, X22)
	a.AddShifted(X16, X26, X22, 0, false)
	a.Load32(X0, X16, 0)
	a.Add32(X1, X1, X0)
	a.MovReg32(X22, X22)
	a.LoadIdx(X2, X26, X22, 4, 4, false, false)
	if got := len(a.B); got != 24 || a.IndexedBaseReuses != 1 {
		t.Fatalf("canonical stable reuse = %d bytes/%d hits, want 24/1", got, a.IndexedBaseReuses)
	}

	var unsafe Asm
	unsafe.DenseIdxDisp = true
	unsafe.ReuseIndexedBase = true
	unsafe.AddShifted(X16, X26, X22, 0, false)
	unsafe.Load32(X0, X16, 0)
	unsafe.Add32(X1, X1, X0)
	unsafe.MovReg32(X22, X22)
	unsafe.LoadIdx(X2, X26, X22, 4, 4, false, false)
	if got := len(unsafe.B); got != 24 || unsafe.IndexedBaseReuses != 0 {
		t.Fatalf("uncanonical stable reuse = %d bytes/%d hits, want 24/0", got, unsafe.IndexedBaseReuses)
	}
}

// Goldens for the scalar-FP + SP + branch batch.
func TestPortFPEncodings(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		{"fadd s0,s1,s2", func(a *Asm) { a.Fadd(X0, X1, X2, false) }, 0x1e222820},
		{"fadd d0,d1,d2", func(a *Asm) { a.Fadd(X0, X1, X2, true) }, 0x1e622820},
		{"fsub s0,s1,s2", func(a *Asm) { a.Fsub(X0, X1, X2, false) }, 0x1e223820},
		{"fmul s0,s1,s2", func(a *Asm) { a.Fmul(X0, X1, X2, false) }, 0x1e220820},
		{"fdiv s0,s1,s2", func(a *Asm) { a.Fdiv(X0, X1, X2, false) }, 0x1e221820},
		{"fsqrt s0,s1", func(a *Asm) { a.Fsqrt(X0, X1, false) }, 0x1e21c020},
		{"fmin s0,s1,s2", func(a *Asm) { a.Fmin(X0, X1, X2, false) }, 0x1e225820},
		{"fminnm s0,s1,s2", func(a *Asm) { a.Fminnm(X0, X1, X2, false) }, 0x1e227820},
		{"fmaxnm s0,s1,s2", func(a *Asm) { a.Fmaxnm(X0, X1, X2, false) }, 0x1e226820},
		{"fminnm d0,d1,d2", func(a *Asm) { a.Fminnm(X0, X1, X2, true) }, 0x1e627820},
		{"fmaxnm d0,d1,d2", func(a *Asm) { a.Fmaxnm(X0, X1, X2, true) }, 0x1e626820},
		{"fmax s0,s1,s2", func(a *Asm) { a.Fmax(X0, X1, X2, false) }, 0x1e224820},
		{"fmov s0,s1", func(a *Asm) { a.FmovReg(X0, X1, false) }, 0x1e204020},
		{"fmov d0,d1", func(a *Asm) { a.FmovReg(X0, X1, true) }, 0x1e604020},
		{"fmov s0,w1", func(a *Asm) { a.FmovFromGpr(X0, X1, false) }, 0x1e270020},
		{"fmov d0,x1", func(a *Asm) { a.FmovFromGpr(X0, X1, true) }, 0x9e670020},
		{"fmov s5,#0.5", func(a *Asm) { a.FmovImm(X5, 0x60, false) }, 0x1e2c1005},
		{"fmov d0,#1.0", func(a *Asm) { a.FmovImm(X0, 0x70, true) }, 0x1e6e1000},
		{"fmov w0,s1", func(a *Asm) { a.FmovToGpr(X0, X1, false) }, 0x1e260020},
		{"fmov x0,d1", func(a *Asm) { a.FmovToGpr(X0, X1, true) }, 0x9e660020},
		{"fcmp s0,s1", func(a *Asm) { a.Fcmp(X0, X1, false) }, 0x1e212000},
		{"fcmp d0,d1", func(a *Asm) { a.Fcmp(X0, X1, true) }, 0x1e612000},
		{"fcmp s3,#0.0", func(a *Asm) { a.FcmpZero(X3, false) }, 0x1e202068},
		{"fcmp d5,#0.0", func(a *Asm) { a.FcmpZero(X5, true) }, 0x1e6020a8},
		{"frintn s0,s1", func(a *Asm) { a.Frint(X0, X1, false, 'n') }, 0x1e244020},
		{"frintm s0,s1", func(a *Asm) { a.Frint(X0, X1, false, 'm') }, 0x1e254020},
		{"frintp s0,s1", func(a *Asm) { a.Frint(X0, X1, false, 'p') }, 0x1e24c020},
		{"frintz s0,s1", func(a *Asm) { a.Frint(X0, X1, false, 'z') }, 0x1e25c020},
		{"fcvtzs w0,s1", func(a *Asm) { a.Fcvtzs(X0, X1, false, false) }, 0x1e380020},
		{"fcvtzs x0,s1", func(a *Asm) { a.Fcvtzs(X0, X1, false, true) }, 0x9e380020},
		{"fcvtzs w0,d1", func(a *Asm) { a.Fcvtzs(X0, X1, true, false) }, 0x1e780020},
		{"fcvtzs x0,d1", func(a *Asm) { a.Fcvtzs(X0, X1, true, true) }, 0x9e780020},
		{"scvtf s0,w1", func(a *Asm) { a.Scvtf(X0, X1, false, false) }, 0x1e220020},
		{"scvtf d0,w1", func(a *Asm) { a.Scvtf(X0, X1, true, false) }, 0x1e620020},
		{"scvtf s0,x1", func(a *Asm) { a.Scvtf(X0, X1, false, true) }, 0x9e220020},
		{"scvtf d0,x1", func(a *Asm) { a.Scvtf(X0, X1, true, true) }, 0x9e620020},
		{"ucvtf s0,w1", func(a *Asm) { a.Ucvtf(X0, X1, false, false) }, 0x1e230020},
		{"ucvtf d0,w1", func(a *Asm) { a.Ucvtf(X0, X1, true, false) }, 0x1e630020},
		{"ucvtf s0,x1", func(a *Asm) { a.Ucvtf(X0, X1, false, true) }, 0x9e230020},
		{"ucvtf d0,x1", func(a *Asm) { a.Ucvtf(X0, X1, true, true) }, 0x9e630020},
		{"fcvt d0,s1", func(a *Asm) { a.FcvtS2D(X0, X1) }, 0x1e22c020},
		{"fcvt s0,d1", func(a *Asm) { a.FcvtD2S(X0, X1) }, 0x1e624020},
		{"sub sp,sp,x0", func(a *Asm) { a.SubSPReg(X0) }, 0xcb2063ff},
		{"add sp,sp,x0", func(a *Asm) { a.AddSPReg(X0) }, 0x8b2063ff},
		{"cmp sp,x0", func(a *Asm) { a.CmpSP64(X0) }, 0xeb2063ff},
		{"bl 0", func(a *Asm) { a.Bl() }, 0x94000000},
		{"adr x0,0", func(a *Asm) { a.Adr(X0) }, 0x10000000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var a Asm
			c.emit(&a)
			if got := word(&a); got != c.want {
				t.Errorf("%s: got %#08x, want %#08x", c.name, got, c.want)
			}
		})
	}
}

// Goldens for the load/store addressing-mode batch.
func TestPortLoadStoreEncodings(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		{"ldrb w0,[x1,x2]", func(a *Asm) { a.LdrIdx(X0, X1, X2, 1, false, false) }, 0x38626820},
		{"ldrsb x0,[x1,x2]", func(a *Asm) { a.LdrIdx(X0, X1, X2, 1, true, true) }, 0x38a26820},
		{"ldrsh x0,[x1,x2]", func(a *Asm) { a.LdrIdx(X0, X1, X2, 2, true, true) }, 0x78a26820},
		{"ldrsw x0,[x1,x2]", func(a *Asm) { a.LdrIdx(X0, X1, X2, 4, true, true) }, 0xb8a26820},
		{"strb w0,[x1,x2]", func(a *Asm) { a.StrIdx(X0, X1, X2, 1) }, 0x38226820},
		{"ldr w0,[x1,w2,uxtw]", func(a *Asm) { a.LdrIdxUXTW(X0, X1, X2, 4, false, false) }, 0xb8624820},
		{"ldrsh w0,[x1,w2,uxtw]", func(a *Asm) { a.LdrIdxUXTW(X0, X1, X2, 2, true, false) }, 0x78e24820},
		{"ldr s0,[x1,#4]", func(a *Asm) { a.LdrS(X0, X1, 4) }, 0xbd400420},
		{"ldr d0,[x1,#8]", func(a *Asm) { a.LdrD(X0, X1, 8) }, 0xfd400420},
		{"str s0,[x1,#4]", func(a *Asm) { a.StrS(X1, 4, X0) }, 0xbd000420},
		{"str d0,[x1,#8]", func(a *Asm) { a.StrD(X1, 8, X0) }, 0xfd000420},
		{"ldr q0,[x1,#16]", func(a *Asm) { a.LdrQ(X0, X1, 16) }, 0x3dc00420},
		{"str q0,[x1,#16]", func(a *Asm) { a.StrQ(X1, 16, X0) }, 0x3d800420},
		{"ldr q0,[x1],#64", func(a *Asm) { a.LdrQPost(X0, X1, 64) }, 0x3cc40420},
		{"str q2,[x3],#64", func(a *Asm) { a.StrQPost(X3, 64, X2) }, 0x3c840462},
		{"add x0,sp,#16", func(a *Asm) { a.LeaSP(X0, 16) }, 0x910043e0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var a Asm
			c.emit(&a)
			if got := word(&a); got != c.want {
				t.Errorf("%s: got %#08x, want %#08x", c.name, got, c.want)
			}
		})
	}
}

// TestPortDispAddressing verifies LoadIdx/StoreIdx fold an encodable nonzero
// displacement into the load/store after computing base+index (goldens from clang).
func TestPortDispAddressing(t *testing.T) {
	words := func(a *Asm) []uint32 {
		out := make([]uint32, 0, len(a.B)/4)
		for i := 0; i+4 <= len(a.B); i += 4 {
			out = append(out, uint32(a.B[i])|uint32(a.B[i+1])<<8|uint32(a.B[i+2])<<16|uint32(a.B[i+3])<<24)
		}
		return out
	}
	eq := func(t *testing.T, got, want []uint32) {
		if len(got) != len(want) {
			t.Fatalf("len %d != %d (%#x)", len(got), len(want), got)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("[%d] %#08x != %#08x", i, got[i], want[i])
			}
		}
	}
	// LoadIdx w0 = [x28 + x9 + 8]  →  add x16,x28,x9 ; ldr w0,[x16,#8]
	var la Asm
	la.DenseIdxDisp = true
	la.LoadIdx(X0, X28, X9, 8, 4, false, false)
	eq(t, words(&la), []uint32{0x8b090390, 0xb9400a00})
	// StoreIdx [x28 + x9 + 8] = w2  →  add ; str w2,[x16,#8]
	var sa Asm
	sa.DenseIdxDisp = true
	sa.StoreIdx(X28, X9, X2, 8, 4)
	eq(t, words(&sa), []uint32{0x8b090390, 0xb9000a02})
	// disp 0 stays a single reg-offset store (no address fold)
	var s0 Asm
	s0.StoreIdx(X28, X9, X2, 0, 4)
	if len(s0.B) != 4 {
		t.Errorf("disp-0 store should be 1 instruction, got %d bytes", len(s0.B))
	}
}

func TestIndexedMemoryAddressingFallbacks(t *testing.T) {
	for _, dense := range []bool{false, true} {
		for _, tc := range []struct {
			name string
			emit func(*Asm)
		}{
			{"load-plain", func(a *Asm) { a.LoadIdx(X0, X1, X2, 0, 1, false, false) }},
			{"load-fold-or-small", func(a *Asm) { a.LoadIdx(X0, X1, X2, 8, 2, true, true) }},
			{"load-large-negative", func(a *Asm) { a.LoadIdx(X0, X1, X2, -0x12345, 4, true, true) }},
			{"load-large-positive", func(a *Asm) { a.LoadIdx(X0, X1, X2, 0x12345, 8, false, true) }},
			{"store-plain", func(a *Asm) { a.StoreIdx(X1, X2, X0, 0, 1) }},
			{"store-fold-or-small", func(a *Asm) { a.StoreIdx(X1, X2, X0, 8, 2) }},
			{"store-large-negative", func(a *Asm) { a.StoreIdx(X1, X2, X0, -0x12345, 4) }},
			{"store-large-positive", func(a *Asm) { a.StoreIdx(X1, X2, X0, 0x12345, 8) }},
			{"load-f32-index", func(a *Asm) { a.LdrFIdx(X0, X1, X2, 0, false) }},
			{"load-f64-fold", func(a *Asm) { a.LdrFIdx(X0, X1, X2, 8, true) }},
			{"store-f32-index", func(a *Asm) { a.StrFIdx(X1, X2, X0, 0, false) }},
			{"store-f64-large", func(a *Asm) { a.StrFIdx(X1, X2, X0, -0x12345, true) }},
			{"load-q-index", func(a *Asm) { a.LdrQIdx(X0, X1, X2, 0) }},
			{"load-q-fold", func(a *Asm) { a.LdrQIdx(X0, X1, X2, 16) }},
			{"store-q-index", func(a *Asm) { a.StrQIdx(X1, X2, X0, 0) }},
			{"store-q-large", func(a *Asm) { a.StrQIdx(X1, X2, X0, -0x12345) }},
			{"q-spill-large", func(a *Asm) { a.LdrQ(X0, X1, 0x12345); a.StrQ(X1, 0x12345, X0) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var a Asm
				a.DenseIdxDisp = dense
				tc.emit(&a)
				if len(a.B) == 0 || len(a.B)%4 != 0 {
					t.Fatalf("dense=%v emitted %d bytes", dense, len(a.B))
				}
			})
		}
	}
}

func TestPortNeon16bLogical(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		{"and v0.16b,v1.16b,v2.16b", func(a *Asm) { a.And16b(X0, X1, X2) }, 0x4e221c20},
		{"orr v0.16b,v1.16b,v2.16b", func(a *Asm) { a.Orr16b(X0, X1, X2) }, 0x4ea21c20},
		{"eor v0.16b,v1.16b,v2.16b", func(a *Asm) { a.Eor16b(X0, X1, X2) }, 0x6e221c20},
		{"mvn v0.16b,v1.16b", func(a *Asm) { a.NeonNot16b(X0, X1) }, 0x6e205820},
		{"bsl v0.16b,v1.16b,v2.16b", func(a *Asm) { a.NeonBsl16b(X0, X1, X2) }, 0x6e621c20},
		{"cnt v0.16b,v1.16b", func(a *Asm) { a.NeonCntB(X0, X1) }, 0x4e205820},
		{"umaxv b0,v1.16b", func(a *Asm) { a.NeonUmaxvB(X0, X1) }, 0x6e30a820},
		{"addv b0,v1.16b", func(a *Asm) { a.NeonAddvB(X0, X1) }, 0x4e31b820},
		{"abs v0.2d,v1.2d", func(a *Asm) { a.NeonAbsD(X0, X1) }, 0x4ee0b820},
		{"uabd v0.16b,v1.16b,v2.16b", func(a *Asm) { a.NeonUabd16b(X0, X1, X2) }, 0x6e227420},
		{"uaddlv h0,v1.16b", func(a *Asm) { a.NeonUaddlv16b(X0, X1) }, 0x6e303820},
		{"umlal2 v0.2d,v1.4s,v2.4s", func(a *Asm) { a.NeonUmlal2DfromS(X0, X1, X2) }, 0x6ea28020},
		{"neg v0.2d,v1.2d", func(a *Asm) { a.NeonNegD(X0, X1) }, 0x6ee0b820},
		{"cmhi v0.16b,v1.16b,v2.16b", func(a *Asm) { a.NeonCmhiB(X0, X1, X2) }, 0x6e223420},
		{"cmhs v0.8h,v1.8h,v2.8h", func(a *Asm) { a.NeonCmhsH(X0, X1, X2) }, 0x6e623c20},
		{"cmge v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonCmgeS(X0, X1, X2) }, 0x4ea23c20},
		{"cmgt v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonCmgtD(X0, X1, X2) }, 0x4ee23420},
		{"cmge v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonCmgeD(X0, X1, X2) }, 0x4ee23c20},
		{"fadd v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFadd(X0, X1, X2, false) }, 0x4e22d420},
		{"fadd v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFadd(X0, X1, X2, true) }, 0x4e62d420},
		{"fsub v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFsub(X0, X1, X2, false) }, 0x4ea2d420},
		{"fsub v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFsub(X0, X1, X2, true) }, 0x4ee2d420},
		{"fmul v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFmul(X0, X1, X2, false) }, 0x6e22dc20},
		{"fmul v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFmul(X0, X1, X2, true) }, 0x6e62dc20},
		{"fdiv v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFdiv(X0, X1, X2, false) }, 0x6e22fc20},
		{"fdiv v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFdiv(X0, X1, X2, true) }, 0x6e62fc20},
		{"fmax v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFmax(X0, X1, X2, false) }, 0x4e22f420},
		{"fmax v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFmax(X0, X1, X2, true) }, 0x4e62f420},
		{"fmin v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonFmin(X0, X1, X2, false) }, 0x4ea2f420},
		{"fmin v0.2d,v1.2d,v2.2d", func(a *Asm) { a.NeonFmin(X0, X1, X2, true) }, 0x4ee2f420},
		{"fabs v0.4s,v1.4s", func(a *Asm) { a.NeonFabs(X0, X1, false) }, 0x4ea0f820},
		{"fneg v0.2d,v1.2d", func(a *Asm) { a.NeonFneg(X0, X1, true) }, 0x6ee0f820},
		{"fsqrt v0.4s,v1.4s", func(a *Asm) { a.NeonFsqrt(X0, X1, false) }, 0x6ea1f820},
		{"fsqrt v0.2d,v1.2d", func(a *Asm) { a.NeonFsqrt(X0, X1, true) }, 0x6ee1f820},
		{"fcvtn v0.2s,v1.2d", func(a *Asm) { a.NeonFcvtnSfromD(X0, X1) }, 0x0e616820},
		{"fcvtl v0.2d,v1.2s", func(a *Asm) { a.NeonFcvtlDfromS(X0, X1) }, 0x0e617820},
		{"scvtf v0.4s,v1.4s", func(a *Asm) { a.NeonScvtfSfromS(X0, X1) }, 0x4e21d820},
		{"ucvtf v0.4s,v1.4s", func(a *Asm) { a.NeonUcvtfSfromS(X0, X1) }, 0x6e21d820},
		{"scvtf v0.2d,v1.2d", func(a *Asm) { a.NeonScvtfDfromD(X0, X1) }, 0x4e61d820},
		{"ucvtf v0.2d,v1.2d", func(a *Asm) { a.NeonUcvtfDfromD(X0, X1) }, 0x6e61d820},
		{"fcvtzs v0.4s,v1.4s", func(a *Asm) { a.NeonFcvtzsSfromS(X0, X1) }, 0x4ea1b820},
		{"fcvtzu v2.4s,v3.4s", func(a *Asm) { a.NeonFcvtzuSfromS(X2, X3) }, 0x6ea1b862},
		{"fcvtzs v0.2d,v1.2d", func(a *Asm) { a.NeonFcvtzsDfromD(X0, X1) }, 0x4ee1b820},
		{"fcvtzu v2.2d,v3.2d", func(a *Asm) { a.NeonFcvtzuDfromD(X2, X3) }, 0x6ee1b862},
		{"frintp v0.4s,v1.4s", func(a *Asm) { a.NeonFrint(X0, X1, false, 'p') }, 0x4ea18820},
		{"frintp v0.2d,v1.2d", func(a *Asm) { a.NeonFrint(X0, X1, true, 'p') }, 0x4ee18820},
		{"frintm v0.4s,v1.4s", func(a *Asm) { a.NeonFrint(X0, X1, false, 'm') }, 0x4e219820},
		{"frintm v0.2d,v1.2d", func(a *Asm) { a.NeonFrint(X0, X1, true, 'm') }, 0x4e619820},
		{"frintz v0.4s,v1.4s", func(a *Asm) { a.NeonFrint(X0, X1, false, 'z') }, 0x4ea19820},
		{"frintz v0.2d,v1.2d", func(a *Asm) { a.NeonFrint(X0, X1, true, 'z') }, 0x4ee19820},
		{"frintn v0.4s,v1.4s", func(a *Asm) { a.NeonFrint(X0, X1, false, 'n') }, 0x4e218820},
		{"frintn v0.2d,v1.2d", func(a *Asm) { a.NeonFrint(X0, X1, true, 'n') }, 0x4e618820},
		{"dup v0.16b,v1.b[0]", func(a *Asm) { a.NeonDupB(X0, X1) }, 0x4e010420},
		{"dup v0.8h,v1.h[0]", func(a *Asm) { a.NeonDupH(X0, X1) }, 0x4e020420},
		{"dup v0.4s,v1.s[0]", func(a *Asm) { a.NeonDupS(X0, X1) }, 0x4e040420},
		{"dup v0.2d,v1.d[0]", func(a *Asm) { a.NeonDupD(X0, X1) }, 0x4e080420},
		{"dup v0.16b,w1", func(a *Asm) { a.NeonDupGprB(X0, X1) }, 0x4e010c20},
		{"dup v2.8h,w3", func(a *Asm) { a.NeonDupGprH(X2, X3) }, 0x4e020c62},
		{"dup v4.4s,w5", func(a *Asm) { a.NeonDupGprS(X4, X5) }, 0x4e040ca4},
		{"dup v6.2d,x7", func(a *Asm) { a.NeonDupGprD(X6, X7) }, 0x4e080ce6},
		{"movi v31.16b,#0xff", func(a *Asm) { a.NeonMoviB(31, 0xff) }, 0x4f07e7ff},
		{"dup v0.4s,v1.s[3]", func(a *Asm) { a.NeonDupLaneS(X0, X1, 3) }, 0x4e1c0420},
		{"dup v2.2d,v3.d[1]", func(a *Asm) { a.NeonDupLaneD(X2, X3, 1) }, 0x4e180462},
		{"ins v4.s[2],v5.s[0]", func(a *Asm) { a.NeonInsLaneS(X4, 2, X5) }, 0x6e1404a4},
		{"ins v6.d[1],v7.d[0]", func(a *Asm) { a.NeonInsLaneD(X6, 1, X7) }, 0x6e1804e6},
		{"saddlp v0.8h,v1.16b", func(a *Asm) { a.NeonSaddlpHfromB(X0, X1) }, 0x4e202820},
		{"uaddlp v0.8h,v1.16b", func(a *Asm) { a.NeonUaddlpHfromB(X0, X1) }, 0x6e202820},
		{"saddlp v0.4s,v1.8h", func(a *Asm) { a.NeonSaddlpSfromH(X0, X1) }, 0x4e602820},
		{"uaddlp v0.4s,v1.8h", func(a *Asm) { a.NeonUaddlpSfromH(X0, X1) }, 0x6e602820},
		{"sxtl v0.8h,v1.8b", func(a *Asm) { a.NeonSxtlHfromB(X0, X1) }, 0x0f08a420},
		{"sxtl2 v0.8h,v1.16b", func(a *Asm) { a.NeonSxtl2HfromB(X0, X1) }, 0x4f08a420},
		{"uxtl v0.8h,v1.8b", func(a *Asm) { a.NeonUxtlHfromB(X0, X1) }, 0x2f08a420},
		{"uxtl2 v0.8h,v1.16b", func(a *Asm) { a.NeonUxtl2HfromB(X0, X1) }, 0x6f08a420},
		{"sxtl v0.4s,v1.4h", func(a *Asm) { a.NeonSxtlSfromH(X0, X1) }, 0x0f10a420},
		{"sxtl2 v0.4s,v1.8h", func(a *Asm) { a.NeonSxtl2SfromH(X0, X1) }, 0x4f10a420},
		{"uxtl v0.4s,v1.4h", func(a *Asm) { a.NeonUxtlSfromH(X0, X1) }, 0x2f10a420},
		{"uxtl2 v0.4s,v1.8h", func(a *Asm) { a.NeonUxtl2SfromH(X0, X1) }, 0x6f10a420},
		{"sxtl v0.2d,v1.2s", func(a *Asm) { a.NeonSxtlDfromS(X0, X1) }, 0x0f20a420},
		{"sxtl2 v0.2d,v1.4s", func(a *Asm) { a.NeonSxtl2DfromS(X0, X1) }, 0x4f20a420},
		{"uxtl v0.2d,v1.2s", func(a *Asm) { a.NeonUxtlDfromS(X0, X1) }, 0x2f20a420},
		{"uxtl2 v0.2d,v1.4s", func(a *Asm) { a.NeonUxtl2DfromS(X0, X1) }, 0x6f20a420},
		{"xtn v0.8b,v1.8h", func(a *Asm) { a.NeonXtnBfromH(X0, X1) }, 0x0e212820},
		{"xtn v0.4h,v1.4s", func(a *Asm) { a.NeonXtnHfromS(X0, X1) }, 0x0e612820},
		{"xtn2 v0.8h,v1.4s", func(a *Asm) { a.NeonXtn2HfromS(X0, X1) }, 0x4e612820},
		{"uzp1 v5.4s,v3.4s,v4.4s", func(a *Asm) { a.NeonUzp1S(X5, X3, X4) }, 0x4e841865},
		{"uzp2 v5.4s,v3.4s,v4.4s", func(a *Asm) { a.NeonUzp2S(X5, X3, X4) }, 0x4e845865},
		{"sqxtn v0.8b,v1.8h", func(a *Asm) { a.NeonSqxtnBfromH(X0, X1) }, 0x0e214820},
		{"sqxtn2 v0.16b,v2.8h", func(a *Asm) { a.NeonSqxtn2BfromH(X0, X2) }, 0x4e214840},
		{"sqxtun v3.8b,v4.8h", func(a *Asm) { a.NeonSqxtunBfromH(X3, X4) }, 0x2e212883},
		{"sqxtun2 v3.16b,v5.8h", func(a *Asm) { a.NeonSqxtun2BfromH(X3, X5) }, 0x6e2128a3},
		{"sqxtn v9.4h,v10.4s", func(a *Asm) { a.NeonSqxtnHfromS(X9, X10) }, 0x0e614949},
		{"sqxtn2 v9.8h,v11.4s", func(a *Asm) { a.NeonSqxtn2HfromS(X9, X11) }, 0x4e614969},
		{"sqxtun v12.4h,v13.4s", func(a *Asm) { a.NeonSqxtunHfromS(X12, X13) }, 0x2e6129ac},
		{"sqxtun2 v12.8h,v14.4s", func(a *Asm) { a.NeonSqxtun2HfromS(X12, X14) }, 0x6e6129cc},
		{"sqxtn v4.2s,v5.2d", func(a *Asm) { a.NeonSqxtnSfromD(X4, X5) }, 0x0ea148a4},
		{"uqxtn v6.2s,v7.2d", func(a *Asm) { a.NeonUqxtnSfromD(X6, X7) }, 0x2ea148e6},
		{"ushr v0.16b,v1.16b,#7", func(a *Asm) { a.NeonUshrB(X0, X1, 7) }, 0x6f090420},
		{"shl v0.16b,v1.16b,#7", func(a *Asm) { a.NeonShlB(X0, X1, 7) }, 0x4f0f5420},
		{"shl v3.4s,v4.4s,#12", func(a *Asm) { a.NeonShlS(X3, X4, 12) }, 0x4f2c5483},
		{"sshr v3.16b,v4.16b,#7", func(a *Asm) { a.NeonSshrB(X3, X4, 7) }, 0x4f090483},
		{"sshr v3.2d,v4.2d,#63", func(a *Asm) { a.NeonSshrD(X3, X4, 63) }, 0x4f410483},
		{"sli v3.4s,v4.4s,#24", func(a *Asm) { a.NeonSliS(X3, X4, 24) }, 0x6f385483},
		{"rev32 v3.8h,v4.8h", func(a *Asm) { a.NeonRev32H(X3, X4) }, 0x6e600883},
		{"zip1 v3.2d,v4.2d,v5.2d", func(a *Asm) { a.NeonZip1D(X3, X4, X5) }, 0x4ec53883},
		{"zip2 v3.2d,v4.2d,v5.2d", func(a *Asm) { a.NeonZip2D(X3, X4, X5) }, 0x4ec57883},
		{"ext v0.16b,v1.16b,v2.16b,#13", func(a *Asm) { a.NeonExt16b(X0, X1, X2, 13) }, 0x6e026820},
		{"addp v0.4s,v1.4s,v2.4s", func(a *Asm) { a.NeonAddpS(X0, X1, X2) }, 0x4ea2bc20},
		{"smull v0.8h,v1.8b,v2.8b", func(a *Asm) { a.NeonSmullHfromB(X0, X1, X2) }, 0x0e22c020},
		{"smull2 v0.8h,v1.16b,v2.16b", func(a *Asm) { a.NeonSmull2HfromB(X0, X1, X2) }, 0x4e22c020},
		{"umull v0.8h,v1.8b,v2.8b", func(a *Asm) { a.NeonUmullHfromB(X0, X1, X2) }, 0x2e22c020},
		{"umull2 v0.8h,v1.16b,v2.16b", func(a *Asm) { a.NeonUmull2HfromB(X0, X1, X2) }, 0x6e22c020},
		{"smull v0.4s,v1.4h,v2.4h", func(a *Asm) { a.NeonSmullSfromH(X0, X1, X2) }, 0x0e62c020},
		{"smull2 v0.4s,v1.8h,v2.8h", func(a *Asm) { a.NeonSmull2SfromH(X0, X1, X2) }, 0x4e62c020},
		{"umull v0.4s,v1.4h,v2.4h", func(a *Asm) { a.NeonUmullSfromH(X0, X1, X2) }, 0x2e62c020},
		{"umull2 v0.4s,v1.8h,v2.8h", func(a *Asm) { a.NeonUmull2SfromH(X0, X1, X2) }, 0x6e62c020},
		{"smull v0.2d,v1.2s,v2.2s", func(a *Asm) { a.NeonSmullDfromS(X0, X1, X2) }, 0x0ea2c020},
		{"smull2 v0.2d,v1.4s,v2.4s", func(a *Asm) { a.NeonSmull2DfromS(X0, X1, X2) }, 0x4ea2c020},
		{"umull v0.2d,v1.2s,v2.2s", func(a *Asm) { a.NeonUmullDfromS(X0, X1, X2) }, 0x2ea2c020},
		{"umull2 v0.2d,v1.4s,v2.4s", func(a *Asm) { a.NeonUmull2DfromS(X0, X1, X2) }, 0x6ea2c020},
		{"ushl v0.16b,v1.16b,v2.16b", func(a *Asm) { a.NeonUshlB(X0, X1, X2) }, 0x6e224420},
		{"sshl v3.16b,v4.16b,v5.16b", func(a *Asm) { a.NeonSshrvB(X3, X4, X5) }, 0x4e254483},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var a Asm
			c.emit(&a)
			if got := word(&a); got != c.want {
				t.Errorf("%s: got %#08x, want %#08x", c.name, got, c.want)
			}
		})
	}
}

func TestAddExtUXTWShiftRejectsInvalidScale(t *testing.T) {
	for _, shift := range []uint8{5, 7, 255} {
		a := Asm{}
		if a.AddExtUXTWShift(X0, X1, X2, shift) || len(a.B) != 0 {
			t.Fatalf("invalid shift %d emitted code", shift)
		}
	}
}

func TestPostIndexLoadStoreEncoding(t *testing.T) {
	cases := []struct {
		name string
		emit func(a *Asm)
		want uint32
	}{
		{"ldrb w3,[x4],#1", func(a *Asm) { a.LdrPost(X3, X4, 1, 1, false, false) }, 0x38401483},
		{"ldrsb w3,[x4],#-1", func(a *Asm) { a.LdrPost(X3, X4, -1, 1, true, false) }, 0x38dff483},
		{"ldrsb x3,[x4],#1", func(a *Asm) { a.LdrPost(X3, X4, 1, 1, true, true) }, 0x38801483},
		{"ldrh w3,[x4],#2", func(a *Asm) { a.LdrPost(X3, X4, 2, 2, false, false) }, 0x78402483},
		{"ldrsh w3,[x4],#-2", func(a *Asm) { a.LdrPost(X3, X4, -2, 2, true, false) }, 0x78dfe483},
		{"ldrsh x3,[x4],#2", func(a *Asm) { a.LdrPost(X3, X4, 2, 2, true, true) }, 0x78802483},
		{"ldr w3,[x4],#4", func(a *Asm) { a.LdrPost(X3, X4, 4, 4, false, false) }, 0xb8404483},
		{"ldrsw x3,[x4],#-4", func(a *Asm) { a.LdrPost(X3, X4, -4, 4, true, true) }, 0xb89fc483},
		{"ldr x3,[x4],#8", func(a *Asm) { a.LdrPost(X3, X4, 8, 8, false, true) }, 0xf8408483},
		{"strb w3,[x4],#1", func(a *Asm) { a.StrPost(X4, 1, X3, 1) }, 0x38001483},
		{"strh w3,[x4],#-2", func(a *Asm) { a.StrPost(X4, -2, X3, 2) }, 0x781fe483},
		{"str w3,[x4],#4", func(a *Asm) { a.StrPost(X4, 4, X3, 4) }, 0xb8004483},
		{"str x3,[x4],#-8", func(a *Asm) { a.StrPost(X4, -8, X3, 8) }, 0xf81f8483},
		{"ldr s5,[x6],#4", func(a *Asm) { a.FLdrPost(5, X6, 4, false) }, 0xbc4044c5},
		{"ldr d5,[x6],#-8", func(a *Asm) { a.FLdrPost(5, X6, -8, true) }, 0xfc5f84c5},
		{"str s5,[x6],#4", func(a *Asm) { a.FStrPost(X6, 4, 5, false) }, 0xbc0044c5},
		{"str d5,[x6],#-8", func(a *Asm) { a.FStrPost(X6, -8, 5, true) }, 0xfc1f84c5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var a Asm
			c.emit(&a)
			if got := word(&a); got != c.want {
				t.Errorf("%s: got %#08x, want %#08x", c.name, got, c.want)
			}
		})
	}
}
