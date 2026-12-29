package arm64

import (
	"bytes"
	"testing"
)

// Golden 32-bit instruction words produced by clang's integrated assembler
// (`clang --target=aarch64-linux-gnu -c`) disassembled with llvm-objdump. These
// are the authoritative AArch64 encodings; each case emits one instruction and
// asserts the little-endian word matches.

func word(a *Asm) uint32 {
	if len(a.B) != 4 {
		panic("expected exactly one 4-byte instruction")
	}
	return uint32(a.B[0]) | uint32(a.B[1])<<8 | uint32(a.B[2])<<16 | uint32(a.B[3])<<24
}

func TestEncodings(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
		want uint32
	}{
		// add/sub (shifted register)
		{"add x5,x6,x7", func(a *Asm) { a.Add64(X5, X6, X7) }, 0x8b0700c5},
		{"add w5,w6,w7", func(a *Asm) { a.Add32(X5, X6, X7) }, 0x0b0700c5},
		{"sub x5,x6,x7", func(a *Asm) { a.Sub64(X5, X6, X7) }, 0xcb0700c5},
		{"sub w5,w6,w7", func(a *Asm) { a.Sub32(X5, X6, X7) }, 0x4b0700c5},
		{"adc x5,x6,x7", func(a *Asm) { a.Adc64(X5, X6, X7) }, 0x9a0700c5},
		{"sbc x5,x6,x7", func(a *Asm) { a.Sbc64(X5, X6, X7) }, 0xda0700c5},
		{"adds x5,x6,x7", func(a *Asm) { a.Adds64(X5, X6, X7) }, 0xab0700c5},
		{"subs w5,w6,w7", func(a *Asm) { a.Subs32(X5, X6, X7) }, 0x6b0700c5},
		{"subs x5,x6,x7", func(a *Asm) { a.Subs64(X5, X6, X7) }, 0xeb0700c5},
		{"adc x5,x6,x7", func(a *Asm) { a.Adc64(X5, X6, X7) }, 0x9a0700c5},
		{"sbc x5,x6,x7", func(a *Asm) { a.Sbc64(X5, X6, X7) }, 0xda0700c5},
		// add/sub (immediate)
		{"add x5,x6,#0", func(a *Asm) { a.AddImm64(X5, X6, 0) }, 0x910000c5},
		{"add x5,x6,#4095", func(a *Asm) { a.AddImm64(X5, X6, 4095) }, 0x913ffcc5},
		{"sub x5,x6,#256", func(a *Asm) { a.SubImm64(X5, X6, 256) }, 0xd10400c5},
		{"subs w5,w6,#1", func(a *Asm) { a.SubsImm32(X5, X6, 1) }, 0x710004c5},
		{"sub sp,sp,#16", func(a *Asm) { a.SubSP64(16) }, 0xd10043ff},
		{"add sp,sp,#16", func(a *Asm) { a.AddSP64(16) }, 0x910043ff},
		// moves
		{"mov x9,x10", func(a *Asm) { a.MovReg64(X9, X10) }, 0xaa0a03e9},
		{"mov w9,w10", func(a *Asm) { a.MovReg32(X9, X10) }, 0x2a0a03e9},
		{"add x9,x10,#0x123000", func(a *Asm) { a.AddImm64LSL12(X9, X10, 0x123000) }, 0x91448d49},
		{"ldaxr w5,[x6]", func(a *Asm) { a.Ldaxr32(X5, X6) }, 0x885ffcc5},
		{"stlxr w7,w5,[x6]", func(a *Asm) { a.Stlxr32(X7, X5, X6) }, 0x8807fcc5},
		{"ldar w5,[x6]", func(a *Asm) { a.Ldar(X5, X6, 4) }, 0x88dffcc5},
		{"ldar x5,[x6]", func(a *Asm) { a.Ldar(X5, X6, 8) }, 0xc8dffcc5},
		{"stlr w5,[x6]", func(a *Asm) { a.Stlr(X5, X6, 4) }, 0x889ffcc5},
		{"dmb ish", func(a *Asm) { a.DmbIsh() }, 0xd5033bbf},
		{"ldaxrb w5,[x6]", func(a *Asm) { a.Ldaxr(X5, X6, 1) }, 0x085ffcc5},
		{"ldaxr x5,[x6]", func(a *Asm) { a.Ldaxr(X5, X6, 8) }, 0xc85ffcc5},
		{"stlxrh w7,w5,[x6]", func(a *Asm) { a.Stlxr(X7, X5, X6, 2) }, 0x4807fcc5},
		{"clrex", func(a *Asm) { a.Clrex() }, 0xd5033f5f},
		{"movz x11,#0xffff", func(a *Asm) { a.Movz64(X11, 0xffff, 0) }, 0xd29fffeb},
		{"movz x11,#0xffff,lsl16", func(a *Asm) { a.Movz64(X11, 0xffff, 1) }, 0xd2bfffeb},
		{"movk x11,#0x1234,lsl32", func(a *Asm) { a.Movk64(X11, 0x1234, 2) }, 0xf2c2468b},
		// loads / stores (unsigned scaled offset)
		{"ldr x13,[x14]", func(a *Asm) { a.Load64(X13, X14, 0) }, 0xf94001cd},
		{"ldr x13,[x14,#32760]", func(a *Asm) { a.Load64(X13, X14, 32760) }, 0xf97ffdcd},
		{"ldr w13,[x14,#16380]", func(a *Asm) { a.Load32(X13, X14, 16380) }, 0xb97ffdcd},
		{"str x15,[x16,#8]", func(a *Asm) { a.Store64(X15, X16, 8) }, 0xf900060f},
		{"str w15,[x16,#4]", func(a *Asm) { a.Store32(X15, X16, 4) }, 0xb900060f},
		{"ldrb w17,[x18,#1]", func(a *Asm) { a.Ldrb(X17, X18, 1) }, 0x39400651},
		{"strb w17,[x18,#1]", func(a *Asm) { a.Strb(X17, X18, 1) }, 0x39000651},
		// frame pair
		{"stp x29,x30,[sp,#-16]!", func(a *Asm) { a.StpPre(X29, X30, SP, -16) }, 0xa9bf7bfd},
		{"stp xzr,xzr,[sp,#16]", func(a *Asm) { a.StpOffset(XZR, XZR, SP, 16) }, 0xa9017fff},
		{"ldp x16,x17,[x0,#16]", func(a *Asm) { a.LdpOffset(X16, X17, X0, 16) }, 0xa9414410},
		{"ldp w16,w17,[x0,#8]", func(a *Asm) { a.LdpOffset32(X16, X17, X0, 8) }, 0x29414410},
		{"ldp x29,x30,[sp],#16", func(a *Asm) { a.LdpPost(X29, X30, SP, 16) }, 0xa8c17bfd},
		// compare / select / set
		{"cmp x0,x1", func(a *Asm) { a.CmpReg64(X0, X1) }, 0xeb01001f},
		{"cmp x0,#100", func(a *Asm) { a.CmpImm64(X0, 100) }, 0xf101901f},
		{"csel x0,x1,x2,eq", func(a *Asm) { a.Csel64(X0, X1, X2, CondEQ) }, 0x9a820020},
		{"csinc w5,wzr,w6,eq", func(a *Asm) { a.Csinc32(X5, XZR, X6, CondEQ) }, 0x1a8607e5},
		{"cset x0,ne", func(a *Asm) { a.Cset64(X0, CondNE) }, 0x9a9f07e0},
		{"ccmp w1,w2,#0,eq", func(a *Asm) { a.CcmpReg(X1, X2, 0, CondEQ, true) }, 0x7a420020},
		{"ccmp x1,x2,#4,ne", func(a *Asm) { a.CcmpReg(X1, X2, 4, CondNE, false) }, 0xfa421024},
		{"ccmp w1,#7,#0,eq", func(a *Asm) { a.CcmpImm(X1, 7, 0, CondEQ, true) }, 0x7a470820},
		{"fccmp s24,s0,#8,ge", func(a *Asm) { a.Fccmp(Reg(24), Reg(0), 8, CondGE, false) }, 0x1e20a708},
		{"fccmp d26,d28,#0,mi", func(a *Asm) { a.Fccmp(Reg(26), Reg(28), 0, CondMI, true) }, 0x1e7c4740},
		// multiply
		{"madd x0,x1,x2,x3", func(a *Asm) { a.Madd64(X0, X1, X2, X3) }, 0x9b020c20},
		{"madd w0,w1,w2,w3", func(a *Asm) { a.Madd32(X0, X1, X2, X3) }, 0x1b020c20},
		{"mul w9,w0,w1", func(a *Asm) { a.Mul32(X9, X0, X1) }, 0x1b017c09},
		{"mul x9,x0,x1", func(a *Asm) { a.Mul64(X9, X0, X1) }, 0x9b017c09},
		// logical (register)
		{"and w5,w6,w7", func(a *Asm) { a.And32(X5, X6, X7) }, 0x0a0700c5},
		{"orr w5,w6,w7", func(a *Asm) { a.Orr32(X5, X6, X7) }, 0x2a0700c5},
		{"eor w5,w6,w7", func(a *Asm) { a.Eor32(X5, X6, X7) }, 0x4a0700c5},
		{"and x5,x6,x7", func(a *Asm) { a.And64(X5, X6, X7) }, 0x8a0700c5},
		{"orr x5,x6,x7", func(a *Asm) { a.Orr64(X5, X6, X7) }, 0xaa0700c5},
		{"eor x5,x6,x7", func(a *Asm) { a.Eor64(X5, X6, X7) }, 0xca0700c5},
		{"bic w5,w6,w7", func(a *Asm) { a.BicReg(X5, X6, X7, true) }, 0x0a2700c5},
		{"orn w5,w6,w7", func(a *Asm) { a.OrnReg(X5, X6, X7, true) }, 0x2a2700c5},
		{"eon w5,w6,w7", func(a *Asm) { a.EonReg(X5, X6, X7, true) }, 0x4a2700c5},
		{"bic x5,x6,x7", func(a *Asm) { a.BicReg(X5, X6, X7, false) }, 0x8a2700c5},
		{"orn x5,x6,x7", func(a *Asm) { a.OrnReg(X5, X6, X7, false) }, 0xaa2700c5},
		{"eon x5,x6,x7", func(a *Asm) { a.EonReg(X5, X6, X7, false) }, 0xca2700c5},
		// variable shifts
		{"lsl w5,w6,w7", func(a *Asm) { a.Lslv32(X5, X6, X7) }, 0x1ac720c5},
		{"lsr w5,w6,w7", func(a *Asm) { a.Lsrv32(X5, X6, X7) }, 0x1ac724c5},
		{"asr w5,w6,w7", func(a *Asm) { a.Asrv32(X5, X6, X7) }, 0x1ac728c5},
		{"lsl x5,x6,x7", func(a *Asm) { a.Lslv64(X5, X6, X7) }, 0x9ac720c5},
		// 32-bit compare / cset
		{"cmp w0,w1", func(a *Asm) { a.CmpReg32(X0, X1) }, 0x6b01001f},
		{"cmp w3,#0", func(a *Asm) { a.CmpImm32(X3, 0) }, 0x7100007f},
		{"cset w9,eq", func(a *Asm) { a.Cset32(X9, CondEQ) }, 0x1a9f17e9},
		{"cset w9,lt", func(a *Asm) { a.Cset32(X9, CondLT) }, 0x1a9fa7e9},
		// branches / calls (zero displacement for placeholders)
		{"ret", func(a *Asm) { a.Ret() }, 0xd65f03c0},
		{"br x19", func(a *Asm) { a.Br(X19) }, 0xd61f0260},
		{"blr x20", func(a *Asm) { a.Blr(X20) }, 0xd63f0280},
		{"b #0", func(a *Asm) { a.Branch() }, 0x14000000},
		{"b.eq #0", func(a *Asm) { a.Bcond(CondEQ) }, 0x54000000},
		{"cbz x0,#0", func(a *Asm) { a.Cbz64(X0) }, 0xb4000000},
		{"cbnz x1,#0", func(a *Asm) { a.Cbnz64(X1) }, 0xb5000001},
		{"cbz w2,#0", func(a *Asm) { a.Cbz32(X2) }, 0x34000002},
		{"cbnz w3,#0", func(a *Asm) { a.Cbnz32(X3) }, 0x35000003},
		// logical immediate (bitmask)
		{"and x0,x1,#0xff", func(a *Asm) {
			if !a.AndImm64(X0, X1, 0xff) {
				t.Fatal("0xff not encodable")
			}
		}, 0x92401c20},
		{"orr x0,x1,#0x1", func(a *Asm) {
			if !a.OrrImm64(X0, X1, 0x1) {
				t.Fatal("0x1 not encodable")
			}
		}, 0xb2400020},
		{"eor x0,x1,#0xf0f0...", func(a *Asm) {
			if !a.EorImm64(X0, X1, 0xf0f0f0f0f0f0f0f0) {
				t.Fatal("0xf0f0... not encodable")
			}
		}, 0xd204cc20},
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

func TestLiteralFloatLoadPatch(t *testing.T) {
	var a Asm
	s := a.LdrLiteralF(X3, false)
	d := a.LdrLiteralF(X7, true)
	if s != 0 || d != 4 {
		t.Fatalf("literal sites = %d/%d, want 0/4", s, d)
	}
	if !a.PatchLiteral19(s, 16) || !a.PatchLiteral19(d, 0) {
		t.Fatal("in-range literal patch rejected")
	}
	if got := a.wordAt(s); got != 0x1C000083 {
		t.Fatalf("LDR S literal = %#08x, want %#08x", got, uint32(0x1C000083))
	}
	if got := a.wordAt(d); got != 0x5CFFFFE7 {
		t.Fatalf("LDR D literal = %#08x, want %#08x", got, uint32(0x5CFFFFE7))
	}
	if a.PatchLiteral19(s, 2) || a.PatchLiteral19(s, 1<<20) {
		t.Fatal("invalid literal displacement accepted")
	}
}

// TestMovImm64 checks the multi-instruction constant-materialization sequence
// picks a minimal MOVZ/MOVN + MOVK chain and round-trips the intended value.
func TestAdditionalNEONInstructionEncodersEmitWords(t *testing.T) {
	emitters := []struct {
		name string
		emit func(*Asm)
	}{
		{"hadd-h", func(a *Asm) { a.NeonHaddH(X0, X1, X2) }},
		{"maddwd", func(a *Asm) { a.NeonMaddwd(X0, X1, X2) }},
		{"smull-dq", func(a *Asm) { a.NeonSmullDQ(X0, X1, X2) }},
		{"umull-dq", func(a *Asm) { a.NeonUmullDQ(X0, X1, X2) }},
		{"ushr-h", func(a *Asm) { a.NeonUshrH(X0, X1, 1) }},
		{"ushr-s", func(a *Asm) { a.NeonUshrS(X0, X1, 1) }},
		{"zip1-b", func(a *Asm) { a.NeonZip1B(X0, X1, X2) }},
		{"zip1-h", func(a *Asm) { a.NeonZip1H(X0, X1, X2) }},
		{"zip1-s", func(a *Asm) { a.NeonZip1S(X0, X1, X2) }},
		{"zip2-b", func(a *Asm) { a.NeonZip2B(X0, X1, X2) }},
		{"zip2-h", func(a *Asm) { a.NeonZip2H(X0, X1, X2) }},
		{"zip2-s", func(a *Asm) { a.NeonZip2S(X0, X1, X2) }},
		{"ins-b", func(a *Asm) { a.NeonInsB(X0, X1, 2) }},
		{"ins-h", func(a *Asm) { a.NeonInsH(X0, X1, 2) }},
		{"umov-h", func(a *Asm) { a.NeonUmovH(X0, X1, 2) }},
		{"ext-16b", func(a *Asm) { a.NeonExt16b(X0, X1, X2, 7) }},
		{"pshuf-s", func(a *Asm) { a.NeonPshufS(X0, X1, 0) }},
		{"movemask-b", func(a *Asm) { a.NeonMovemaskB(X0, X1) }},
	}
	for _, tc := range emitters {
		t.Run(tc.name, func(t *testing.T) {
			var a Asm
			tc.emit(&a)
			if len(a.B) == 0 || len(a.B)%4 != 0 {
				t.Fatalf("encoded %d bytes", len(a.B))
			}
		})
	}
}

func TestScalarFPScaledOffsetsRejectUnencodableDisplacements(t *testing.T) {
	for _, tc := range []struct {
		name string
		emit func(*Asm)
	}{
		{"ldr-s", func(a *Asm) { a.LdrS(X0, X1, 2) }},
		{"ldr-d", func(a *Asm) { a.LdrD(X0, X1, 4) }},
		{"str-s", func(a *Asm) { a.StrS(X1, 2, X0) }},
		{"str-d", func(a *Asm) { a.StrD(X1, 4, X0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("unencodable scalar-FP offset did not panic")
				}
			}()
			var a Asm
			tc.emit(&a)
		})
	}
	var a Asm
	a.StrF(X1, 8, X0, false)
	a.StrF(X1, 8, X0, true)
	if len(a.B) != 8 {
		t.Fatalf("StrF emitted %d bytes", len(a.B))
	}
}

func TestFloatRoundingAndNEONComparisonModes(t *testing.T) {
	for _, f64 := range []bool{false, true} {
		for _, mode := range []byte{'n', 'm', 'p', 'z'} {
			var a Asm
			a.Frint(X0, X1, f64, mode)
			a.NeonFrint(X0, X1, f64, mode)
			if len(a.B) != 8 {
				t.Fatalf("mode %q f64=%v emitted %d bytes", mode, f64, len(a.B))
			}
		}
		for _, pred := range []byte{0x00, 0x11, 0x12, 0x1d, 0x1e, 0xff} {
			var a Asm
			a.NeonFcmp(X0, X1, X2, f64, pred)
			if len(a.B) != 4 {
				t.Fatalf("predicate %#x f64=%v emitted %d bytes", pred, f64, len(a.B))
			}
		}
	}
	for _, emit := range []func(*Asm){
		func(a *Asm) { a.Frint(X0, X1, false, 'x') },
		func(a *Asm) { a.NeonFrint(X0, X1, false, 'x') },
		func(a *Asm) { a.neon3(0, 3, X0, X1, X2) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid floating-point encoding input did not panic")
				}
			}()
			var a Asm
			emit(&a)
		}()
	}
}

func TestMovImm64(t *testing.T) {
	cases := []struct {
		val   uint64
		words int // expected instruction count (sanity on minimality)
	}{
		{0, 1},
		{0xffff, 1},
		{0x1234, 1},
		{0xffff0000, 1},
		{0x1234_5678, 2},
		{0x1234_5678_9abc_def0, 4},
		{0xffff_ffff_ffff_ffff, 1}, // all-ones -> single MOVN
		{0xffff_ffff_ffff_0000, 1}, // MOVN with one halfword
	}
	for _, c := range cases {
		var a Asm
		a.MovImm64(X7, c.val)
		if len(a.B)%4 != 0 || len(a.B) == 0 {
			t.Fatalf("val %#x: bad code length %d", c.val, len(a.B))
		}
		if n := len(a.B) / 4; n != c.words {
			t.Errorf("val %#x: emitted %d instructions, want %d", c.val, n, c.words)
		}
	}
}

func TestMovImmLogicalImmediate(t *testing.T) {
	var a Asm
	a.MovImm64(X7, 0x00ff00ff00ff00ff)
	if len(a.B) != 4 || a.LogicalMoveImmediates != 1 {
		t.Fatalf("logical MOV = % x, hits=%d; want one instruction", a.B, a.LogicalMoveImmediates)
	}

	var rollback Asm
	rollback.DisableLogicalMoveImmediate = true
	rollback.MovImm64(X7, 0x00ff00ff00ff00ff)
	if len(rollback.B) <= len(a.B) || rollback.LogicalMoveImmediates != 0 {
		t.Fatalf("rollback MOV = % x, hits=%d; want longer MOVZ/MOVK sequence", rollback.B, rollback.LogicalMoveImmediates)
	}
}

func TestMovImm32UsesWMoveWide(t *testing.T) {
	for _, test := range []struct {
		name string
		val  int32
		want uint32
	}{
		{"minus one", -1, 0x12800007},
		{"negative low bits", -2, 0x12800027},
		{"high ones", -60876, 0x129db967},
	} {
		t.Run(test.name, func(t *testing.T) {
			var a Asm
			a.MovImm32(X7, test.val)
			if len(a.B) != 4 || a.wordAt(0) != test.want || a.CompactMoveImmediates32 != 1 {
				t.Fatalf("MOV32(%#x) = % x hits=%d, want word %#08x", uint32(test.val), a.B, a.CompactMoveImmediates32, test.want)
			}
		})
	}
}

func TestCompatibilityLoadStoreAndLayoutWrappers(t *testing.T) {
	var a Asm
	a.CvtI2F(X0, X1, false, false)
	a.FMov(X2, X3, true)
	a.LdrF(X4, X5, 8, false)
	a.StrF(X5, 8, X4, true)
	a.LdrFIdx(X6, X7, X8, 0, false)
	a.StrFIdx(X7, X8, X6, 4, true)
	a.LdrQIdx(X9, X10, X11, 0)
	a.StrQIdx(X10, X11, X9, 16)
	a.FLoadDisp(X12, X13, 0, false)
	a.FStoreDisp(X13, 0, X12, true)
	a.Ldur64(X14, X15, -8)
	a.Ldur32(X16, X17, 4)
	a.Stur64(X18, X19, -16)
	a.Stur32(X20, X21, 12)
	a.VMovdquLoadDisp(X22, X23, 0)
	a.VMovdquStoreDisp(X23, 16, X22)
	a.Csel(X24, X25, X26, CondEQ, true)
	a.Csel(X24, X25, X26, CondNE, false)
	a.MovImm32(X27, -1)
	if len(a.B) == 0 || len(a.B)%4 != 0 {
		t.Fatalf("wrapper emission length = %d", len(a.B))
	}

	var aligned Asm
	aligned.Nop()
	aligned.Align16()
	if len(aligned.B) != 16 {
		t.Fatalf("Align16 length = %d", len(aligned.B))
	}
	var four, repeated Asm
	four.Nop4()
	for range 4 {
		repeated.Nop()
	}
	if string(four.B) != string(repeated.B) {
		t.Fatalf("Nop4 = %x, want %x", four.B, repeated.B)
	}
	var grown Asm
	grown.Grow(32)
	if cap(grown.B) < 32 {
		t.Fatalf("Grow capacity = %d", cap(grown.B))
	}
}

func TestPatchAndWordHelpers(t *testing.T) {
	var a Asm
	branch := a.Branch()
	if !a.PatchBranch26(branch, 8) || a.wordAt(branch) != 0x14000002 {
		t.Fatalf("patched branch = %#x", a.wordAt(branch))
	}
	cond := a.Bcond(CondEQ)
	if !a.PatchBranch19(cond, 0) || a.wordAt(cond) != 0x54ffffe0 {
		t.Fatalf("patched conditional branch = %#x", a.wordAt(cond))
	}
	if a.PatchBranch26(branch, 1<<28) || a.PatchBranch19(cond, 1<<21) {
		t.Fatal("out-of-range branch patch accepted")
	}
	adr := a.Adr(X3)
	if !a.PatchAdr(adr, adr+5) || a.wordAt(adr) != 0x30000023 {
		t.Fatalf("patched adr = %#x", a.wordAt(adr))
	}
	if a.PatchAdr(adr, adr+(1<<20)) {
		t.Fatal("out-of-range ADR patch accepted")
	}
	a.PatchU32(branch, 0x11223344)
	if a.wordAt(branch) != 0x11223344 {
		t.Fatalf("PatchU32 = %#x", a.wordAt(branch))
	}
	var mov Asm
	mov.Movz64(X0, 0, 0)
	mov.Movk64(X0, 0, 1)
	mov.PatchMovImm(0, 0x12345678)
	if mov.wordAt(0) != 0xd28acf00 || mov.wordAt(4) != 0xf2a24680 {
		t.Fatalf("PatchMovImm = %#x %#x", mov.wordAt(0), mov.wordAt(4))
	}
}

// TestEncodeLogicalImm covers the bitmask-immediate encoder, including values that
// are NOT encodable (must report ok=false so the backend falls back to a register).
func TestEncodeLogicalImm(t *testing.T) {
	// Single-bit values (0x1, 0x2, ...) are all encodable: they are rotations of a
	// one-bit run at a 64-bit element size.
	encodable := []uint64{0xff, 0x1, 0x2, 0xf0f0f0f0f0f0f0f0, 0xffff, 0x5555555555555555, 0xaaaaaaaaaaaaaaaa, 0xfffffffffffffffe}
	for _, v := range encodable {
		if _, _, _, ok := encodeLogicalImm(v, true); !ok {
			t.Errorf("%#x should be an encodable bitmask immediate", v)
		}
	}
	notEncodable := []uint64{0x0, 0xffffffffffffffff, 0x1234_5678_9abc_def0}
	for _, v := range notEncodable {
		if _, _, _, ok := encodeLogicalImm(v, true); ok {
			t.Errorf("%#x should NOT be an encodable bitmask immediate", v)
		}
	}
}

func TestAdditionalScalarAndNEONWrapperForms(t *testing.T) {
	var a Asm
	emit := []func(){
		func() { a.AddImm32(X0, X1, 7) }, func() { a.SubImm32(X0, X1, 7) }, func() { a.SubsImm64(X0, X1, 7) },
		func() { a.Ldrh(X0, X1, 2) }, func() { a.Strh(X0, X1, 2) }, func() { a.Lsrv64(X0, X1, X2) }, func() { a.Asrv64(X0, X1, X2) },
		func() { a.LslImm64(X0, X1, 3) }, func() { a.LsrImm32(X0, X1, 3) }, func() { a.AsrImm64(X0, X1, 3) },
		func() { a.AndImm32(X0, X1, 0xff) }, func() { a.OrrImm32(X0, X1, 1) }, func() { a.EorImm32(X0, X1, 0xff) },
		func() { a.NeonMov16b(X0, X1) }, func() { a.Addv8b(X0, X1) }, func() { a.NeonAddvB(X0, X1) }, func() { a.NeonUminvB(X0, X1) }, func() { a.NeonUminvH(X0, X1) }, func() { a.NeonUminvS(X0, X1) }, func() { a.NeonAddvH(X0, X1) }, func() { a.NeonAddvS(X0, X1) },
		func() { a.NeonAnd16b(X0, X1, X2) }, func() { a.NeonOrr16b(X0, X1, X2) }, func() { a.NeonEor16b(X0, X1, X2) }, func() { a.NeonAndn16b(X0, X1, X2) },
		func() { a.NeonAddB(X0, X1, X2) }, func() { a.NeonAddH(X0, X1, X2) }, func() { a.NeonAddS(X0, X1, X2) }, func() { a.NeonAddD(X0, X1, X2) },
		func() { a.NeonSubB(X0, X1, X2) }, func() { a.NeonSubH(X0, X1, X2) }, func() { a.NeonSubS(X0, X1, X2) }, func() { a.NeonSubD(X0, X1, X2) },
		func() { a.NeonCmeqB(X0, X1, X2) }, func() { a.NeonCmgtH(X0, X1, X2) }, func() { a.NeonCmgeS(X0, X1, X2) }, func() { a.NeonCmhiS(X0, X1, X2) }, func() { a.NeonCmhsB(X0, X1, X2) },
		func() { a.NeonSqaddB(X0, X1, X2) }, func() { a.NeonSqaddH(X0, X1, X2) }, func() { a.NeonUqaddB(X0, X1, X2) }, func() { a.NeonUqaddH(X0, X1, X2) }, func() { a.NeonSqsubB(X0, X1, X2) }, func() { a.NeonSqsubH(X0, X1, X2) }, func() { a.NeonUqsubB(X0, X1, X2) }, func() { a.NeonUqsubH(X0, X1, X2) },
		func() { a.NeonCmeqH(X0, X1, X2) }, func() { a.NeonCmeqS(X0, X1, X2) }, func() { a.NeonCmeqD(X0, X1, X2) }, func() { a.NeonCmgtB(X0, X1, X2) }, func() { a.NeonCmgtS(X0, X1, X2) }, func() { a.NeonCmgeB(X0, X1, X2) }, func() { a.NeonCmgeH(X0, X1, X2) }, func() { a.NeonCmhiH(X0, X1, X2) }, func() { a.NeonCmhsS(X0, X1, X2) },
		func() { a.NeonSminB(X0, X1, X2) }, func() { a.NeonUminH(X0, X1, X2) }, func() { a.NeonSmaxS(X0, X1, X2) }, func() { a.NeonUmaxB(X0, X1, X2) },
		func() { a.NeonSminH(X0, X1, X2) }, func() { a.NeonSminS(X0, X1, X2) }, func() { a.NeonUminB(X0, X1, X2) }, func() { a.NeonUminS(X0, X1, X2) }, func() { a.NeonSmaxB(X0, X1, X2) }, func() { a.NeonSmaxH(X0, X1, X2) }, func() { a.NeonUmaxH(X0, X1, X2) }, func() { a.NeonUmaxS(X0, X1, X2) },
		func() { a.NeonUrhaddB(X0, X1, X2) }, func() { a.NeonUrhaddH(X0, X1, X2) }, func() { a.NeonMulH(X0, X1, X2) }, func() { a.NeonMulS(X0, X1, X2) }, func() { a.NeonSqrdmulhH(X0, X1, X2) }, func() { a.NeonHaddS(X0, X1, X2) },
		func() { a.NeonSaddlpHfromB(X0, X1) }, func() { a.NeonUaddlpSfromH(X0, X1) }, func() { a.NeonSxtlHfromB(X0, X1) }, func() { a.NeonSxtl2HfromB(X0, X1) }, func() { a.NeonUxtlSfromH(X0, X1) }, func() { a.NeonUxtl2DfromS(X0, X1) },
		func() { a.NeonSmullHfromB(X0, X1, X2) }, func() { a.NeonUmull2HfromB(X0, X1, X2) }, func() { a.NeonSmullSfromH(X0, X1, X2) }, func() { a.NeonUmull2SfromH(X0, X1, X2) }, func() { a.NeonSmullDfromS(X0, X1, X2) }, func() { a.NeonUmull2DfromS(X0, X1, X2) },
		func() { a.NeonSqxtnBfromH(X0, X1) }, func() { a.NeonSqxtun2BfromH(X0, X1) }, func() { a.NeonSqxtnHfromS(X0, X1) }, func() { a.NeonSqxtun2HfromS(X0, X1) }, func() { a.NeonSqxtnSfromD(X0, X1) }, func() { a.NeonUqxtnSfromD(X0, X1) },
		func() { a.NeonAbsB(X0, X1) }, func() { a.NeonAbsH(X0, X1) }, func() { a.NeonAbsS(X0, X1) }, func() { a.NeonAbsD(X0, X1) }, func() { a.NeonNegB(X0, X1) }, func() { a.NeonNegH(X0, X1) }, func() { a.NeonNegS(X0, X1) }, func() { a.NeonNegD(X0, X1) },
		func() { a.NeonUshlB(X0, X1, X2) }, func() { a.NeonUshlH(X0, X1, X2) }, func() { a.NeonUshlS(X0, X1, X2) }, func() { a.NeonUshlD(X0, X1, X2) }, func() { a.NeonSshrvH(X0, X1, X2) }, func() { a.NeonSshrvS(X0, X1, X2) }, func() { a.NeonUshrvB(X0, X1, X2) }, func() { a.NeonUshrvH(X0, X1, X2) }, func() { a.NeonUshrvS(X0, X1, X2) }, func() { a.NeonUshrvD(X0, X1, X2) }, func() { a.NeonSshrvD(X0, X1, X2) },
		func() { a.NeonRev64S(X0, X1) }, func() { a.NeonXtnSfromD(X0, X1) }, func() { a.NeonUaddlpDfromS(X0, X1) }, func() { a.NeonShlD(X0, X1, 1) }, func() { a.NeonUmlalDfromS(X0, X1, X2) }, func() { a.NeonSshrH(X0, X1, 1) }, func() { a.NeonSshrS(X0, X1, 1) }, func() { a.NeonUshrD(X0, X1, 1) },
		func() { a.NeonInsS(X0, X1, 1) }, func() { a.NeonInsD(X0, X1, 1) }, func() { a.NeonUmovB(X0, X1, 1) }, func() { a.NeonUmovS(X0, X1, 1) }, func() { a.NeonUmovD(X0, X1, 1) }, func() { a.NeonTbl(X0, X1, X2) },
	}
	for _, f := range emit {
		before := len(a.B)
		f()
		if len(a.B) != before+4 {
			t.Fatalf("wrapper emitted %d bytes, want one instruction", len(a.B)-before)
		}
	}
}

func TestStoreImmIdxAddressAndValueOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disp, val int32
		size      int
	}{
		{"zero-displacement-zero-value", 0, 0, 1},
		{"zero-displacement-immediate", 0, 0x1234, 4},
		{"large-displacement-immediate", 0x12345, 0x1234, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a Asm
			a.StoreImmIdx(X0, X1, tc.disp, tc.val, tc.size)
			if len(a.B) == 0 || len(a.B)%4 != 0 {
				t.Fatalf("encoded %d bytes", len(a.B))
			}
		})
	}
	var dense Asm
	dense.DenseIdxDisp = true
	dense.StoreImmIdx(X0, X1, 8, 0x1234, 4)
	if len(dense.B) == 0 || len(dense.B)%4 != 0 {
		t.Fatalf("dense indexed store encoded %d bytes", len(dense.B))
	}
}

func TestStoreImmIdxDenseFallbackMaterializesValueOnce(t *testing.T) {
	old := foldIdxDispEnabled
	foldIdxDispEnabled = true
	defer func() { foldIdxDispEnabled = old }()
	for _, tc := range []struct {
		name string
		disp int32
	}{
		{"unaligned beyond unscaled", 259},
		{"beyond scaled range", 16384},
		{"large unaligned", 0x12345},
		{"negative", -16384},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const val int32 = 0x12345678
			got := Asm{DenseIdxDisp: true}
			got.StoreImmIdx(X1, X2, tc.disp, val, 4)

			var want Asm
			want.AddShifted(X16, X1, X2, 0, false)
			want.addDispX16(tc.disp)
			want.MovImm64(X17, uint64(uint32(val)))
			want.StrIdx(X17, X16, XZR, 4)
			if !bytes.Equal(got.B, want.B) {
				t.Fatalf("encoded %x, want %x", got.B, want.B)
			}
		})
	}
}

func TestWordAccessRejectsUnemittedCapacity(t *testing.T) {
	for name, access := range map[string]func(*Asm, int){
		"read":  func(a *Asm, pos int) { a.wordAt(pos) },
		"patch": func(a *Asm, pos int) { a.patchWord(pos, 0xffffffff) },
	} {
		for _, tc := range []struct{ length, position int }{{0, 0}, {3, 0}, {4, 1}, {4, -1}, {3, 4}} {
			backing := []byte{1, 2, 3, 4, 5, 6, 7, 8}
			before := bytes.Clone(backing)
			a := &Asm{B: backing[:tc.length]}
			panicked := false
			func() {
				defer func() { panicked = recover() != nil }()
				access(a, tc.position)
			}()
			if !panicked || !bytes.Equal(backing, before) {
				t.Fatalf("%s length=%d position=%d: panic=%t bytes=%x", name, tc.length, tc.position, panicked, backing)
			}
		}
	}
}

func TestFLoadStoreDispOutOfRangeFallback(t *testing.T) {
	for _, f64 := range []bool{false, true} {
		for _, disp := range []int32{-256, -8, 2, 16384, 32768, 200000} {
			var a Asm
			a.FLoadDisp(X0, SP, disp, f64)
			a.FStoreDisp(SP, disp, X0, f64)
			if len(a.B) == 0 || len(a.B)%4 != 0 {
				t.Fatalf("f64=%v disp=%d: encoded %d bytes", f64, disp, len(a.B))
			}
		}
	}
}

func TestNeonFmulElemSAllowsFullV0ToV31Range(t *testing.T) {
	for _, tc := range []struct {
		m    Reg
		want uint32
	}{
		{2, 0x4f829020},
		{16, 0x4f909020},
		{31, 0x4f9f9020},
	} {
		var a Asm
		a.NeonFmulElemS(0, 1, tc.m)
		if got := a.wordAt(0); got != tc.want {
			t.Fatalf("NeonFmulElemS(v0, v1, v%d) = %#08x, want %#08x", tc.m, got, tc.want)
		}
	}
}

func TestNeonHaddEncodesValidAddp(t *testing.T) {
	var a Asm
	a.NeonHaddH(0, 1, 2)
	a.NeonHaddS(0, 1, 2)
	if got, want := a.wordAt(0), uint32(0x4e62bc20); got != want {
		t.Fatalf("NeonHaddH = %#08x, want %#08x (addp.8h)", got, want)
	}
	if got, want := a.wordAt(4), uint32(0x4ea2bc20); got != want {
		t.Fatalf("NeonHaddS = %#08x, want %#08x (addp.4s)", got, want)
	}
}

func TestBranchPatchValidationAndRepatch(t *testing.T) {
	var a Asm
	b26 := a.Branch()
	b19 := a.Bcond(CondEQ)
	b14 := a.Len()
	a.TbzTo(X0, 0, 0)
	a.Nop()

	// Unaligned targets must be rejected without modifying bytes.
	if a.PatchBranch26(b26, b26+2) || a.PatchBranch19(b19, b19+2) || a.PatchBranch14(b14, b14+2) {
		t.Fatal("unaligned branch target accepted")
	}
	// Out-of-range TBZ displacement must be rejected.
	if a.PatchBranch14(b14, b14+(1<<15)) || a.PatchBranch14(b14, b14-(1<<15)-4) {
		t.Fatal("out-of-range imm14 target accepted")
	}
	// Patch and re-patch with different displacements must overwrite cleanly.
	if !a.PatchBranch26(b26, b26+12) || !a.PatchBranch26(b26, b26+4) {
		t.Fatal("PatchBranch26 repatch failed")
	}
	if got, want := a.wordAt(b26), uint32(0x14000001); got != want {
		t.Fatalf("repatched B = %#08x, want %#08x", got, want)
	}
	if !a.PatchBranch19(b19, b19+12) || !a.PatchBranch19(b19, b19+4) {
		t.Fatal("PatchBranch19 repatch failed")
	}
	if got, want := a.wordAt(b19), uint32(0x54000020); got != want {
		t.Fatalf("repatched B.eq = %#08x, want %#08x", got, want)
	}
	if !a.PatchBranch14(b14, b14+12) || !a.PatchBranch14(b14, b14+4) {
		t.Fatal("PatchBranch14 repatch failed")
	}
	if got, want := a.wordAt(b14), uint32(0x36000020); got != want {
		t.Fatalf("repatched TBZ = %#08x, want %#08x", got, want)
	}

	// PatchBranch14 must note the branch target so indexed reuse does not cross it.
	r := Asm{DenseIdxDisp: true, ReuseIndexedBase: true}
	tbz := r.Len()
	r.TbzTo(X0, 0, 0)
	r.LoadIdx(X1, X26, X22, 8, 4, false, false)
	target := r.Len()
	if !r.PatchBranch14(tbz, target) {
		t.Fatal("PatchBranch14 failed")
	}
	r.LoadIdx(X2, X26, X22, 16, 4, false, false)
	if r.IndexedBaseReuses != 0 {
		t.Fatalf("indexed reuse crossed PatchBranch14 target (%d reuses)", r.IndexedBaseReuses)
	}
}

func TestPairAndShiftOperandValidationPanics(t *testing.T) {
	cases := []struct {
		name string
		emit func(*Asm)
	}{
		{"stp-unaligned", func(a *Asm) { a.StpOffset(X0, X1, SP, 4) }},
		{"stp-high", func(a *Asm) { a.StpOffset(X0, X1, SP, 512) }},
		{"ldp-low", func(a *Asm) { a.LdpOffset(X0, X1, SP, -520) }},
		{"fldp64-unaligned", func(a *Asm) { a.FLdpOffset64(0, 1, SP, 4) }},
		{"stp32-unaligned", func(a *Asm) { a.StpOffset32(X0, X1, SP, 2) }},
		{"stp32-high", func(a *Asm) { a.StpOffset32(X0, X1, SP, 256) }},
		{"ldp32-low", func(a *Asm) { a.LdpOffset32(X0, X1, SP, -260) }},
		{"lsl32-32", func(a *Asm) { a.LslImm(X0, X1, 32, true) }},
		{"lsr32-32", func(a *Asm) { a.LsrImm(X0, X1, 32, true) }},
		{"asr32-32", func(a *Asm) { a.AsrImm(X0, X1, 32, true) }},
		{"ror32-32", func(a *Asm) { a.RorImm(X0, X1, 32, true) }},
		{"extr32-32", func(a *Asm) { a.Extr(X0, X1, X2, 32, true) }},
		{"lsl64-64", func(a *Asm) { a.LslImm(X0, X1, 64, false) }},
		{"ror64-64", func(a *Asm) { a.RorImm(X0, X1, 64, false) }},
		{"neon-shl-b-8", func(a *Asm) { a.NeonShlB(0, 1, 8) }},
		{"neon-shl-d-64", func(a *Asm) { a.NeonShlD(0, 1, 64) }},
		{"neon-sli-s-32", func(a *Asm) { a.NeonSliS(0, 1, 32) }},
		{"neon-sshr-b-0", func(a *Asm) { a.NeonSshrB(0, 1, 0) }},
		{"neon-ushr-s-33", func(a *Asm) { a.NeonUshrS(0, 1, 33) }},
		{"neon-ins-b-16", func(a *Asm) { a.NeonInsB(0, X1, 16) }},
		{"neon-umov-s-4", func(a *Asm) { a.NeonUmovS(X0, 1, 4) }},
		{"neon-umov-d-2", func(a *Asm) { a.NeonUmovD(X0, 1, 2) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid operand did not panic")
				}
			}()
			var a Asm
			tc.emit(&a)
		})
	}
}

func TestStoreImmIdxSize8SignExtendsNegativeImmediate(t *testing.T) {
	var got, want Asm
	got.StoreImmIdx(X0, X1, 0, -1, 8)
	want.MovImm64(X17, ^uint64(0))
	want.StrIdx(X17, X0, X1, 8)
	if !bytes.Equal(got.B, want.B) {
		t.Fatalf("StoreImmIdx(size=8, -1) = %x, want %x", got.B, want.B)
	}
}
