// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo

#include "textflag.h"

// func validateFuncFastAsm(args *fastValidateArgs)
//
// Validates an entire scalar Wasm function in a single zero-spill ARM64 loop.
// Returns okOut=1 on complete validation (csp==0 && curPtr==dataEnd), or
// okOut=0 to fall back to the general Go validator on any complex op or error.
//
// Control frame bit layout in cbuf[0..63] (uint64):
//   bits  0..15: height (0..255)
//   bits 16..18: kind (0=func, 1=block, 2=loop, 3=if)
//   bits 19..21: outEff (0=void, 1..5=scalar)
//   bit      22: unreachable
//   bit      23: ifSeenElse
//
// Signature layout in funcSigs / typeSigs (uint64):
//   bits  0..4:  nParams (0..16)
//   bits  5..7:  resEff (0..5)
//   bit      8:  valid (1)
//   bits  9..56: param[0..15] (3 bits each)
//
// Register map:
//   R19 = args pointer
//   R0  = curPtr
//   R1  = dataEnd
//   R2  = localsPtr
//   R3  = localsLen
//   R4  = sbufPtr
//   R5  = sp
//   R6  = relHeight (current frame height)
//   R7  = address (effectValue)
//   R8  = flags:
//         bit0=mem, bit1=signExt, bit2=ctrl, bit3=loop, bit4=global,
//         bit5=call, bit6=memGrow, bit7=satTrunc, bit8=bulkMem, bit9=callIndirect
//   R9  = &scalarNumericTable[0]
//   R10 = &memScalarTable[0]
//   R11 = &scalarOpClass[0]
//   R12 = &branch_table
//   R20 = cbufPtr
//   R21 = csp (1..64)
//   R22 = topUnreach (0 or 1)
//   R13..R17, R23..R26 = scratch
TEXT ·validateFuncFastAsm(SB), NOSPLIT|NOFRAME, $0-8
	MOVD	args+0(FP), R19
	LDP	0(R19), (R0, R1)	// curPtr, dataEnd
	LDP	16(R19), (R2, R3)	// localsPtr, localsLen
	LDP	32(R19), (R4, R20)	// sbufPtr, cbufPtr
	LDP	96(R19), (R7, R13)	// address, funcResEff
	MOVD	120(R19), R11		// &scalarOpClass[0]
	LDP	128(R19), (R9, R10)	// &scalarNumericTable[0], &memScalarTable[0]
	LSL	$19, R13, R13		// cbuf[0] = height=0 | kind=0 | outEff<<19
	MOVD	R13, (R20)
	MOVD	$0, R5			// sp = 0
	MOVD	$0, R6			// relHeight = 0
	MOVD	$0, R8			// flags = 0
	MOVD	$1, R21			// csp = 1
	MOVD	$0, R22			// topUnreach = 0
	ADR	branch_table, R12

loop:
	CMP	R1, R0
	BHS	fail
	MOVBU	(R0), R13		// opcode
	CBNZ	R22, unreach_dispatch
	MOVBU	(R11)(R13), R14		// cls = scalarOpClass[opcode]
	ADD	R14<<2, R12, R15
	JMP	(R15)

unreach_dispatch:
	// In unreachable state, handle immediate `end` (0x0b) or `else` (0x05);
	// fall back to Go for any dead code after br/return/unreachable.
	CMP	$0x0b, R13
	BEQ	op_end
	CMP	$0x05, R13
	BEQ	op_else
	B	fail

branch_table:
	B	fail			// 0: scalarClsSlow
	B	op_local_get		// 1: scalarClsLocalGet
	B	op_local_set		// 2: scalarClsLocalSet
	B	op_local_tee		// 3: scalarClsLocalTee
	B	op_const_i32		// 4: scalarClsConstI32
	B	op_const_i64		// 5: scalarClsConstI64
	B	op_binary		// 6: scalarClsBinary
	B	op_unary		// 7: scalarClsUnary
	B	op_load			// 8: scalarClsLoad
	B	op_store		// 9: scalarClsStore
	B	op_br			// 10: scalarClsBr
	B	op_br_if		// 11: scalarClsBrIf
	B	op_end			// 12: scalarClsEnd
	B	op_block		// 13: scalarClsBlock
	B	op_else			// 14: scalarClsElse
	B	op_global		// 15: scalarClsGlobal
	B	op_call			// 16: scalarClsCall
	B	op_misc			// 17: scalarClsMisc

// Threaded dispatch macro for handlers that never set topUnreach (R22==0).
#define DISPATCH_NEXT \
	CMP	R1, R0; \
	BHS	fail; \
	MOVBU	(R0), R13; \
	MOVBU	(R11)(R13), R14; \
	ADD	R14<<2, R12, R15; \
	JMP	(R15)

op_local_get:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBNZ	$7, R13, local_get_leb2
local_get_idx_ok:
	CMP	R3, R13
	BHS	fail
	CMP	$256, R5
	BHS	fail
	MOVBU	(R2)(R13), R14
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	DISPATCH_NEXT
local_get_leb2:
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	TBNZ	$7, R14, fail
	AND	$0x7f, R13, R13
	ORR	R14<<7, R13, R13
	B	local_get_idx_ok

op_local_set:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBNZ	$7, R13, local_set_leb2
local_set_idx_ok:
	CMP	R3, R13
	BHS	fail
	CMP	R6, R5
	BLE	fail
	MOVBU	(R2)(R13), R14
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R14, R17
	BNE	fail
	MOVD	R15, R5
	MOVD	R16, R0
	DISPATCH_NEXT
local_set_leb2:
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	TBNZ	$7, R14, fail
	AND	$0x7f, R13, R13
	ORR	R14<<7, R13, R13
	B	local_set_idx_ok

op_local_tee:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBNZ	$7, R13, local_tee_leb2
local_tee_idx_ok:
	CMP	R3, R13
	BHS	fail
	CMP	R6, R5
	BLE	fail
	MOVBU	(R2)(R13), R14
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R14, R17
	BNE	fail
	MOVD	R16, R0
	DISPATCH_NEXT
local_tee_leb2:
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	TBNZ	$7, R14, fail
	AND	$0x7f, R13, R13
	ORR	R14<<7, R13, R13
	B	local_tee_idx_ok

op_const_i32:
	MOVD	$1, R14
	CMP	$256, R5
	BHS	fail
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBNZ	$7, R13, const_i32_leb_slow
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	DISPATCH_NEXT

const_i32_leb_slow:
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R13
	TBZ	$7, R13, const_leb_ok
	ADD	$4, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	3(R0), R13
	TBZ	$7, R13, const_leb_ok
	ADD	$5, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	4(R0), R13
	TBZ	$7, R13, const_leb_ok
	// 5th byte of signed i32 LEB128: bit 7 == 0 and bits 3..6 all 0 or all 1
	ADD	$6, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	5(R0), R13
	TBNZ	$7, R13, fail
	ADD	$8, R13, R15
	TST	$0x70, R15
	BNE	fail
const_leb_ok:
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	B	loop

op_const_i64:
	MOVD	$2, R14
	CMP	$256, R5
	BHS	fail
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBNZ	$7, R13, const_i64_leb_slow
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	B	loop

const_i64_leb_slow:
	// Bytes 2..9 (offsets 2..9 from R0, i.e. 2nd..9th LEB bytes)
	MOVD	$8, R15			// up to 8 more interior bytes
	ADD	$2, R0, R16
const_i64_loop:
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R13
	ADD	$1, R16, R16
	TBZ	$7, R13, const_leb_ok
	SUBS	$1, R15, R15
	BNE	const_i64_loop
	// 10th byte of signed i64 LEB128: must be 0x00 or 0x7f
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R13
	ADD	$1, R16, R16
	CBZ	R13, const_leb_ok
	CMP	$0x7f, R13
	BEQ	const_leb_ok
	B	fail

op_binary:
	SUB	R6, R5, R16
	CMP	$2, R16
	BLT	fail
	MOVHU	(R9)(R13<<1), R14
	AND	$7, R14, R15
	SUB	$1, R5, R16
	MOVBU	(R4)(R16), R17
	CMP	R15, R17
	BNE	fail
	SUB	$2, R5, R16
	MOVBU	(R4)(R16), R17
	CMP	R15, R17
	BNE	fail
	UBFX	$3, R14, $3, R15
	MOVB	R15, (R4)(R16)
	SUB	$1, R5, R5
	ADD	$1, R0, R0
	DISPATCH_NEXT

op_unary:
	CMP	R6, R5
	BLE	fail
	MOVHU	(R9)(R13<<1), R14
	AND	$7, R14, R15
	SUB	$1, R5, R16
	MOVBU	(R4)(R16), R17
	CMP	R15, R17
	BNE	fail
	UBFX	$3, R14, $3, R15
	MOVB	R15, (R4)(R16)
	TBZ	$8, R14, unary_no_sext
	ORR	$2, R8, R8
unary_no_sext:
	ADD	$1, R0, R0
	DISPATCH_NEXT

op_load:
	CBZ	R7, fail
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	(R10)(R13), R14
	AND	$3, R14, R15
	MOVBU	1(R0), R17
	CMP	R15, R17
	BHI	fail
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17
	BNE	fail
	MOVBU	2(R0), R13
	TBNZ	$7, R13, load_leb_slow
	LSR	$3, R14, R14
	MOVB	R14, (R4)(R15)
	ORR	$1, R8, R8
	MOVD	R16, R0
	DISPATCH_NEXT

load_leb_slow:
	ADD	$4, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	3(R0), R13
	TBZ	$7, R13, load_leb_ok
	ADD	$5, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	4(R0), R13
	TBZ	$7, R13, load_leb_ok
	ADD	$6, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	5(R0), R13
	TBZ	$7, R13, load_leb_ok
	// 5th byte of unsigned u32 LEB128: must be < 0x10 (4 bits)
	ADD	$7, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	6(R0), R13
	CMP	$0x10, R13
	BHS	fail
load_leb_ok:
	LSR	$3, R14, R14
	MOVB	R14, (R4)(R15)
	ORR	$1, R8, R8
	MOVD	R16, R0
	B	loop

op_store:
	CBZ	R7, fail
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	(R10)(R13), R14
	AND	$3, R14, R15
	MOVBU	1(R0), R17
	CMP	R15, R17
	BHI	fail
	SUB	R6, R5, R15
	CMP	$2, R15
	BLT	fail
	LSR	$3, R14, R14
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R14, R17
	BNE	fail
	SUB	$2, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17
	BNE	fail
	MOVBU	2(R0), R13
	TBNZ	$7, R13, store_leb_slow
	MOVD	R15, R5
	ORR	$1, R8, R8
	MOVD	R16, R0
	DISPATCH_NEXT

store_leb_slow:
	ADD	$4, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	3(R0), R13
	TBZ	$7, R13, store_leb_ok
	ADD	$5, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	4(R0), R13
	TBZ	$7, R13, store_leb_ok
	ADD	$6, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	5(R0), R13
	TBZ	$7, R13, store_leb_ok
	// 5th byte of unsigned u32 LEB128: must be < 0x10 (4 bits)
	ADD	$7, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	6(R0), R13
	CMP	$0x10, R13
	BHS	fail
store_leb_ok:
	MOVD	R15, R5
	ORR	$1, R8, R8
	MOVD	R16, R0
	B	loop

op_br:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13		// depth
	TBNZ	$7, R13, fail
	CMP	R21, R13
	BHS	fail			// depth >= csp
	SUB	$1, R21, R14
	SUB	R13, R14, R14		// targetIdx = csp - 1 - depth
	MOVD	(R20)(R14<<3), R15	// target frame
	UBFX	$16, R15, $3, R17	// kind
	CMP	$2, R17			// loop label has 0 args
	BEQ	br_void
	UBFX	$19, R15, $3, R17	// outEff
	CBZ	R17, br_void
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	R17, R15
	BNE	fail
br_void:
	MOVD	R6, R5			// sp = relHeight
	MOVD	$1, R22			// topUnreach = 1
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15
	ORR	$(1<<22), R15, R15
	MOVD	R15, (R20)(R14<<3)
	ORR	$4, R8, R8		// HasControl
	MOVD	R16, R0
	B	loop

op_br_if:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13		// depth
	TBNZ	$7, R13, fail
	CMP	R21, R13
	BHS	fail
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	$1, R15			// condition must be i32
	BNE	fail
	SUB	$1, R21, R15
	SUB	R13, R15, R15
	MOVD	(R20)(R15<<3), R15
	UBFX	$16, R15, $3, R17
	CMP	$2, R17
	BEQ	br_if_ok
	UBFX	$19, R15, $3, R17
	CBZ	R17, br_if_ok
	CMP	R6, R14
	BLE	fail
	SUB	$1, R14, R15
	MOVBU	(R4)(R15), R15
	CMP	R17, R15
	BNE	fail
br_if_ok:
	MOVD	R14, R5			// sp--
	ORR	$4, R8, R8		// HasControl
	MOVD	R16, R0
	DISPATCH_NEXT

op_block:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	CMP	$64, R21
	BHS	fail			// csp >= 64
	MOVBU	1(R0), R14		// blocktype byte
	MOVD	$0, R15			// outEff = 0
	CMP	$0x40, R14
	BEQ	blk_bt_ok
	CMP	$0x7f, R14
	BEQ	blk_i32
	CMP	$0x7e, R14
	BEQ	blk_i64
	CMP	$0x7d, R14
	BEQ	blk_f32
	CMP	$0x7c, R14
	BNE	fail
	MOVD	$4, R15
	B	blk_bt_ok
blk_i32:
	MOVD	$1, R15
	B	blk_bt_ok
blk_i64:
	MOVD	$2, R15
	B	blk_bt_ok
blk_f32:
	MOVD	$3, R15
blk_bt_ok:
	// opcode in R13: 0x02=block(1), 0x03=loop(2), 0x04=if(3)
	SUB	$1, R13, R17		// kind = opcode - 1
	CMP	$3, R17			// if?
	BNE	blk_not_if
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R23
	CMP	$1, R23			// cond == i32
	BNE	fail
	MOVD	R14, R5			// sp--
	B	blk_push
blk_not_if:
	CMP	$2, R17			// loop?
	BNE	blk_push
	ORR	$8, R8, R8		// HasLoop
blk_push:
	// frame = sp | (kind << 16) | (outEff << 19)
	ORR	R17<<16, R5, R14
	ORR	R15<<19, R14, R14
	MOVD	R14, (R20)(R21<<3)
	ADD	$1, R21, R21
	MOVD	R5, R6			// relHeight = sp
	MOVD	$0, R22			// topUnreach = 0
	ORR	$4, R8, R8		// HasControl
	MOVD	R16, R0
	B	loop

op_else:
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15	// top frame
	UBFX	$16, R15, $3, R17	// kind
	CMP	$3, R17			// must be if
	BNE	fail
	TBNZ	$23, R15, fail		// must not have seen else
	CBNZ	R22, else_unreach
	UBFX	$19, R15, $3, R17	// outEff
	CBNZ	R17, else_has_out
	CMP	R6, R5
	BNE	fail
	B	else_ok
else_has_out:
	ADD	$1, R6, R23
	CMP	R23, R5
	BNE	fail
	MOVBU	(R4)(R6), R23
	CMP	R17, R23
	BNE	fail
else_unreach:
else_ok:
	BIC	$(1<<22), R15, R15	// clear unreachable
	ORR	$(1<<23), R15, R15	// set ifSeenElse
	MOVD	R15, (R20)(R14<<3)
	MOVD	R6, R5			// sp = relHeight
	MOVD	$0, R22			// topUnreach = 0
	ADD	$1, R0, R0
	B	loop

op_end:
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15	// top frame
	UBFX	$19, R15, $3, R17	// outEff
	UBFX	$16, R15, $3, R23	// kind
	// If without else cannot have non-empty outEff
	CMP	$3, R23
	BNE	end_if_ok
	TBNZ	$23, R15, end_if_ok
	CBNZ	R17, fail
end_if_ok:
	CBNZ	R22, end_unreach
	CBNZ	R17, end_has_out
	CMP	R6, R5
	BNE	fail
	B	end_pop
end_has_out:
	ADD	$1, R6, R23
	CMP	R23, R5
	BNE	fail
	MOVBU	(R4)(R6), R23
	CMP	R17, R23
	BNE	fail
	B	end_pop
end_unreach:
	MOVD	R6, R5
	CBZ	R17, end_pop
	CMP	$256, R5
	BHS	fail
	MOVB	R17, (R4)(R5)
	ADD	$1, R5, R5
end_pop:
	ADD	$1, R0, R0
	MOVD	R14, R21		// csp--
	CBZ	R21, end_func
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15	// parent frame
	AND	$0xffff, R15, R6	// relHeight = parent.height
	UBFX	$22, R15, $1, R22	// topUnreach = parent.unreachable
	B	loop

end_func:
	CMP	R1, R0
	BNE	fail
	MOVD	R8, 144(R19)		// flagsOut
	MOVD	$1, R13
	MOVD	R13, 152(R19)		// okOut = 1
	RET

op_global:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R14		// gidx
	TBNZ	$7, R14, global_leb2
global_idx_ok:
	LDP	48(R19), (R23, R24)	// globalsPtr, globalsLen
	CMP	R24, R14
	BHS	fail
	MOVBU	(R23)(R14), R15		// entry = eff | (mut<<3)
	CBZ	R15, fail
	AND	$7, R15, R17		// eff
	CMP	$0x23, R13		// global.get?
	BNE	op_global_set
	CMP	$256, R5
	BHS	fail
	MOVB	R17, (R4)(R5)
	ADD	$1, R5, R5
	ORR	$16, R8, R8		// TouchesGlobal
	MOVD	R16, R0
	B	loop
global_leb2:
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R15
	TBNZ	$7, R15, fail
	AND	$0x7f, R14, R14
	ORR	R15<<7, R14, R14
	B	global_idx_ok
op_global_set:
	TBZ	$3, R15, fail		// must be mutable
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R25
	CMP	R17, R25
	BNE	fail
	MOVD	R14, R5
	ORR	$16, R8, R8
	MOVD	R16, R0
	B	loop

op_call:
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R13
	TBZ	$7, R13, call_idx_ok
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	TBNZ	$7, R14, fail
	AND	$0x7f, R13, R13
	ORR	R14<<7, R13, R13
call_idx_ok:
	LDP	64(R19), (R23, R24)	// funcSigsPtr, funcSigsLen
	CMP	R24, R13
	BHS	fail
	MOVD	(R23)(R13<<3), R14	// sig (uint64)
	CBZ	R14, fail
	ORR	$32, R8, R8		// HasDirectCall | MayCollect
call_apply_sig:
	// R14 = sig (uint64), R16 = next curPtr
	AND	$31, R14, R15		// nParams (0..16)
	SUB	R6, R5, R17		// sp - relHeight
	CMP	R15, R17
	BLT	fail
	SUB	R15, R5, R17		// pBase = sp - nParams
	CBZ	R15, call_params_done
	LSR	$9, R14, R23		// param bits
	MOVD	R17, R24		// cursor = pBase
call_param_loop:
	AND	$7, R23, R25
	MOVBU	(R4)(R24), R26
	CMP	R25, R26
	BNE	fail
	LSR	$3, R23, R23
	ADD	$1, R24, R24
	SUBS	$1, R15, R15
	BNE	call_param_loop
call_params_done:
	UBFX	$5, R14, $3, R15	// resEff
	CBZ	R15, call_void
	CMP	$256, R17
	BHS	fail
	MOVB	R15, (R4)(R17)
	ADD	$1, R17, R5
	MOVD	R16, R0
	DISPATCH_NEXT
call_void:
	MOVD	R17, R5
	MOVD	R16, R0
	DISPATCH_NEXT

op_misc:
	CMP	$0x01, R13		// nop
	BNE	misc_drop
	ADD	$1, R0, R0
	B	loop
misc_drop:
	CMP	$0x1a, R13		// drop
	BNE	misc_select
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R5
	ADD	$1, R0, R0
	B	loop
misc_select:
	CMP	$0x1b, R13		// select
	BNE	misc_f32
	SUB	R6, R5, R15
	CMP	$3, R15
	BLT	fail
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R14
	CMP	$1, R14
	BNE	fail
	SUB	$2, R5, R15
	MOVBU	(R4)(R15), R14
	SUB	$3, R5, R16
	MOVBU	(R4)(R16), R17
	CMP	R14, R17
	BNE	fail
	MOVD	R15, R5
	ADD	$1, R0, R0
	B	loop
misc_f32:
	CMP	$0x43, R13
	BNE	misc_f64
	CMP	$256, R5
	BHS	fail
	ADD	$5, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVD	$3, R14
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	B	loop
misc_f64:
	CMP	$0x44, R13
	BNE	misc_return
	CMP	$256, R5
	BHS	fail
	ADD	$9, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVD	$4, R14
	MOVB	R14, (R4)(R5)
	ADD	$1, R5, R5
	MOVD	R16, R0
	B	loop
misc_return:
	CMP	$0x0f, R13		// return
	BNE	misc_unreach
	MOVD	(R20), R15		// cbuf[0] (func frame)
	UBFX	$19, R15, $3, R17	// func outEff
	CBZ	R17, ret_void
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	R17, R15
	BNE	fail
ret_void:
	MOVD	R6, R5
	MOVD	$1, R22
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15
	ORR	$(1<<22), R15, R15
	MOVD	R15, (R20)(R14<<3)
	ORR	$4, R8, R8
	ADD	$1, R0, R0
	B	loop
misc_unreach:
	CMP	$0x00, R13		// unreachable
	BNE	misc_br_table
	MOVD	R6, R5
	MOVD	$1, R22
	SUB	$1, R21, R14
	MOVD	(R20)(R14<<3), R15
	ORR	$(1<<22), R15, R15
	MOVD	R15, (R20)(R14<<3)
	ORR	$4, R8, R8
	ADD	$1, R0, R0
	B	loop

misc_br_table:
	CMP	$0x0e, R13		// br_table
	BNE	misc_call_indirect
	// Pop i32 selector
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	$1, R15
	BNE	fail
	MOVD	R14, R5			// sp--
	// Read target count (1- or 2-byte LEB128)
	ADD	$1, R0, R16
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R23
	ADD	$1, R16, R16
	TBZ	$7, R23, bt_cnt_ok
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R24
	TBNZ	$7, R24, fail
	ADD	$1, R16, R16
	AND	$0x7f, R23, R23
	ORR	R24<<7, R23, R23
bt_cnt_ok:
	// First target establishes wantEff (R25); loop processes count remaining targets
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R13
	TBNZ	$7, R13, fail
	ADD	$1, R16, R16
	CMP	R21, R13
	BHS	fail
	SUB	$1, R21, R14
	SUB	R13, R14, R14
	MOVD	(R20)(R14<<3), R15
	MOVD	$0, R25			// wantEff = 0
	UBFX	$16, R15, $3, R17
	CMP	$2, R17			// loop -> 0
	BEQ	bt_first_ok
	UBFX	$19, R15, $3, R25	// outEff
bt_first_ok:
	CBZ	R23, bt_targets_done
bt_target_loop:
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R13
	TBNZ	$7, R13, fail
	ADD	$1, R16, R16
	CMP	R21, R13
	BHS	fail
	SUB	$1, R21, R14
	SUB	R13, R14, R14
	MOVD	(R20)(R14<<3), R15
	MOVD	$0, R26
	UBFX	$16, R15, $3, R17
	CMP	$2, R17
	BEQ	bt_cmp_eff
	UBFX	$19, R15, $3, R26
bt_cmp_eff:
	CMP	R25, R26
	BNE	fail
	SUBS	$1, R23, R23
	BNE	bt_target_loop
bt_targets_done:
	CBZ	R25, br_void
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	R25, R15
	BNE	fail
	B	br_void

misc_call_indirect:
	CMP	$0x11, R13		// call_indirect
	BNE	misc_mem_size
	MOVD	112(R19), R14		// table0FuncRef
	CBZ	R14, fail
	ADD	$1, R0, R16
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R13		// typeIdx
	ADD	$1, R16, R16
	TBZ	$7, R13, ci_type_ok
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R14
	TBNZ	$7, R14, fail
	ADD	$1, R16, R16
	AND	$0x7f, R13, R13
	ORR	R14<<7, R13, R13
ci_type_ok:
	CMP	R1, R16
	BHS	fail
	MOVBU	(R16), R14		// tableIdx must be 0
	CBNZ	R14, fail
	ADD	$1, R16, R16
	// Pop i32 table index
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	$1, R15
	BNE	fail
	MOVD	R14, R5			// sp--
	LDP	80(R19), (R23, R24)	// typeSigsPtr, typeSigsLen
	CMP	R24, R13
	BHS	fail
	MOVD	(R23)(R13<<3), R14	// sig (uint64)
	CBZ	R14, fail
	ORR	$512, R8, R8		// HasIndirectCall | TouchesTable | MayCollect
	B	call_apply_sig

misc_mem_size:
	CMP	$0x3f, R13		// memory.size
	BNE	misc_mem_grow
	CBZ	R7, fail
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R14
	CBNZ	R14, fail		// memidx 0 only
	CMP	$256, R5
	BHS	fail
	MOVB	R7, (R4)(R5)
	ADD	$1, R5, R5
	ORR	$1, R8, R8
	MOVD	R16, R0
	B	loop

misc_mem_grow:
	CMP	$0x40, R13		// memory.grow
	BNE	misc_fc
	CBZ	R7, fail
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R14
	CBNZ	R14, fail		// memidx 0 only
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R14
	MOVBU	(R4)(R14), R15
	CMP	R7, R15
	BNE	fail
	ORR	$65, R8, R8		// bit0 (mem) | bit6 (memGrow)
	MOVD	R16, R0
	B	loop

misc_fc:
	CMP	$0xfc, R13
	BNE	fail
	ADD	$2, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	1(R0), R14		// sub-opcode
	CMP	$8, R14
	BLO	fc_trunc_sat
	CMP	$10, R14
	BEQ	fc_mem_copy
	CMP	$11, R14
	BNE	fail
	// 0xfc 0x0b 0x00: memory.fill (dst:addr, val:i32, n:addr)
	CBZ	R7, fail
	ADD	$3, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	CBNZ	R14, fail
	SUB	R6, R5, R15
	CMP	$3, R15
	BLT	fail
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17			// n == addr
	BNE	fail
	SUB	$2, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	$1, R17			// val == i32
	BNE	fail
	SUB	$3, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17			// dst == addr
	BNE	fail
	MOVD	R15, R5
	ORR	$257, R8, R8		// bit0 (mem) | bit8 (bulkMem)
	MOVD	R16, R0
	B	loop

fc_mem_copy:
	// 0xfc 0x0a 0x00 0x00: memory.copy (dst:addr, src:addr, n:addr)
	CBZ	R7, fail
	ADD	$4, R0, R16
	CMP	R1, R16
	BHI	fail
	MOVBU	2(R0), R14
	MOVBU	3(R0), R15
	ORR	R14, R15, R14
	CBNZ	R14, fail
	SUB	R6, R5, R15
	CMP	$3, R15
	BLT	fail
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17
	BNE	fail
	SUB	$2, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17
	BNE	fail
	SUB	$3, R5, R15
	MOVBU	(R4)(R15), R17
	CMP	R7, R17
	BNE	fail
	MOVD	R15, R5
	ORR	$257, R8, R8		// bit0 (mem) | bit8 (bulkMem)
	MOVD	R16, R0
	B	loop

fc_trunc_sat:
	// 0..1: f32->i32, 2..3: f64->i32, 4..5: f32->i64, 6..7: f64->i64
	CMP	R6, R5
	BLE	fail
	SUB	$1, R5, R15
	MOVBU	(R4)(R15), R17
	// pop = (R14 & 2) ? f64(4) : f32(3)
	UBFX	$1, R14, $1, R23
	ADD	$3, R23, R23
	CMP	R23, R17
	BNE	fail
	// push = (R14 & 4) ? i64(2) : i32(1)
	UBFX	$2, R14, $1, R23
	ADD	$1, R23, R23
	MOVB	R23, (R4)(R15)
	ORR	$128, R8, R8		// bit7 (satTrunc)
	MOVD	R16, R0
	B	loop

fail:
	MOVD	$0, 152(R19)		// okOut = 0
	RET
