// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !tinygo

#include "textflag.h"

// func validateFuncFastAsm(args *fastValidateArgs)
//
// Validates an entire scalar Wasm function in a single AMD64 loop.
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
// Register map (R14 = g, BP/SP untouched):
//   R15 = args pointer
//   SI  = curPtr
//   DI  = dataEnd
//   R8  = sbufPtr
//   R9  = sp
//   R10 = relHeight
//   R11 = cbufPtr
//   R12 = csp (1..64)
//   R13 = flags
//   BX  = topUnreach (0 or 1)
//   AX, CX, DX = scratch
TEXT ·validateFuncFastAsm(SB), NOSPLIT|NOFRAME, $0-8
	MOVQ	args+0(FP), R15
	MOVQ	0(R15), SI		// curPtr
	MOVQ	8(R15), DI		// dataEnd
	MOVQ	32(R15), R8		// sbufPtr
	MOVQ	40(R15), R11		// cbufPtr
	MOVQ	104(R15), AX		// funcResEff
	SHLQ	$19, AX			// cbuf[0] = height=0 | kind=0 | outEff<<19
	MOVQ	AX, (R11)
	XORL	R9, R9			// sp = 0
	XORL	R10, R10		// relHeight = 0
	XORL	R13, R13		// flags = 0
	MOVL	$1, R12			// csp = 1
	XORL	BX, BX			// topUnreach = 0

loop:
	CMPQ	SI, DI
	JAE	fail
	MOVBLZX	(SI), AX		// opcode
	TESTQ	BX, BX
	JNZ	unreach_dispatch
	MOVQ	120(R15), DX		// &scalarOpClass[0]
	MOVBLZX	(DX)(AX*1), CX		// cls
	CMPB	CL, $8
	JA	cls_gt8
	CMPB	CL, $4
	JA	cls_5_8
	CMPB	CL, $1
	JE	op_local_get
	CMPB	CL, $4
	JE	op_const_i32
	CMPB	CL, $2
	JE	op_local_set
	CMPB	CL, $3
	JE	op_local_tee
	JMP	fail

cls_5_8:
	CMPB	CL, $6
	JE	op_binary
	CMPB	CL, $8
	JE	op_load
	CMPB	CL, $7
	JE	op_unary
	JMP	op_const_i64

cls_gt8:
	CMPB	CL, $13
	JA	cls_14_17
	CMPB	CL, $9
	JE	op_store
	CMPB	CL, $12
	JE	op_end
	CMPB	CL, $13
	JE	op_block
	CMPB	CL, $11
	JE	op_br_if
	JMP	op_br

cls_14_17:
	CMPB	CL, $16
	JE	op_call
	CMPB	CL, $15
	JE	op_global
	CMPB	CL, $17
	JE	op_misc
	JMP	op_else

unreach_dispatch:
	CMPB	AL, $0x0b
	JE	op_end
	CMPB	AL, $0x05
	JE	op_else
	JMP	fail

op_local_get:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	TESTB	$0x80, AL
	JNZ	local_get_leb2
local_get_idx_ok:
	CMPQ	AX, 24(R15)		// idx >= localsLen
	JAE	fail
	CMPQ	R9, $256
	JAE	fail
	MOVQ	16(R15), CX		// localsPtr
	MOVB	(CX)(AX*1), AL
	MOVB	AL, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop
local_get_leb2:
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), CX
	TESTB	$0x80, CL
	JNZ	fail
	ANDL	$0x7f, AX
	SHLL	$7, CX
	ORL	CX, AX
	JMP	local_get_idx_ok

op_local_set:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	TESTB	$0x80, AL
	JNZ	local_set_leb2
local_set_idx_ok:
	CMPQ	AX, 24(R15)
	JAE	fail
	CMPQ	R9, R10
	JLE	fail
	MOVQ	16(R15), CX
	MOVBLZX	(CX)(AX*1), AX
	DECQ	R9
	CMPB	(R8)(R9*1), AL
	JNE	fail
	MOVQ	DX, SI
	JMP	loop
local_set_leb2:
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), CX
	TESTB	$0x80, CL
	JNZ	fail
	ANDL	$0x7f, AX
	SHLL	$7, CX
	ORL	CX, AX
	JMP	local_set_idx_ok

op_local_tee:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	TESTB	$0x80, AL
	JNZ	local_tee_leb2
local_tee_idx_ok:
	CMPQ	AX, 24(R15)
	JAE	fail
	CMPQ	R9, R10
	JLE	fail
	MOVQ	16(R15), CX
	MOVBLZX	(CX)(AX*1), AX
	CMPB	-1(R8)(R9*1), AL
	JNE	fail
	MOVQ	DX, SI
	JMP	loop
local_tee_leb2:
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), CX
	TESTB	$0x80, CL
	JNZ	fail
	ANDL	$0x7f, AX
	SHLL	$7, CX
	ORL	CX, AX
	JMP	local_tee_idx_ok

op_const_i32:
	CMPQ	R9, $256
	JAE	fail
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	TESTB	$0x80, AL
	JNZ	const_i32_leb_slow
	MOVB	$1, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop

const_i32_leb_slow:
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 2(SI)
	JZ	const_i32_ok
	LEAQ	4(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 3(SI)
	JZ	const_i32_ok
	LEAQ	5(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 4(SI)
	JZ	const_i32_ok
	LEAQ	6(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	5(SI), AX
	TESTB	$0x80, AL
	JNZ	fail
	ADDL	$8, AX
	TESTB	$0x70, AL
	JNZ	fail
const_i32_ok:
	MOVB	$1, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop

op_const_i64:
	CMPQ	R9, $256
	JAE	fail
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 1(SI)
	JNZ	const_i64_leb_slow
	MOVB	$2, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop

const_i64_leb_slow:
	MOVL	$8, CX
	LEAQ	2(SI), DX
const_i64_loop:
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX
	INCQ	DX
	TESTB	$0x80, AL
	JZ	const_i64_ok
	DECL	CX
	JNZ	const_i64_loop
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX
	INCQ	DX
	TESTL	AX, AX
	JZ	const_i64_ok
	CMPB	AL, $0x7f
	JNE	fail
const_i64_ok:
	MOVB	$2, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop

op_binary:
	MOVQ	R9, DX
	SUBQ	R10, DX
	CMPQ	DX, $2
	JL	fail
	MOVQ	128(R15), DX		// &scalarNumericTable[0]
	MOVWLZX	(DX)(AX*2), AX
	MOVL	AX, CX
	ANDL	$7, CX
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	CMPB	-2(R8)(R9*1), CL
	JNE	fail
	SHRL	$3, AX
	ANDL	$7, AX
	MOVB	AL, -2(R8)(R9*1)
	DECQ	R9
	INCQ	SI
	JMP	loop

op_unary:
	CMPQ	R9, R10
	JLE	fail
	MOVQ	128(R15), DX
	MOVWLZX	(DX)(AX*2), AX
	MOVL	AX, CX
	ANDL	$7, CX
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	MOVL	AX, CX
	SHRL	$3, CX
	ANDL	$7, CX
	MOVB	CL, -1(R8)(R9*1)
	TESTL	$256, AX
	JZ	unary_no_sext
	ORQ	$2, R13
unary_no_sext:
	INCQ	SI
	JMP	loop

op_load:
	MOVQ	96(R15), CX		// address
	TESTQ	CX, CX
	JZ	fail
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVQ	136(R15), CX		// &memScalarTable[0]
	MOVBLZX	(CX)(AX*1), AX		// entry = maxAlign | (eff << 3)
	MOVL	AX, CX
	ANDL	$3, CX
	CMPB	1(SI), CL
	JA	fail
	CMPQ	R9, R10
	JLE	fail
	MOVQ	96(R15), CX		// address
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	TESTB	$0x80, 2(SI)
	JNZ	load_leb_slow
	SHRL	$3, AX
	MOVB	AL, -1(R8)(R9*1)
	ORQ	$1, R13
	MOVQ	DX, SI
	JMP	loop

load_leb_slow:
	LEAQ	4(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 3(SI)
	JZ	load_leb_ok
	LEAQ	5(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 4(SI)
	JZ	load_leb_ok
	LEAQ	6(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 5(SI)
	JZ	load_leb_ok
	LEAQ	7(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPB	6(SI), $0x10
	JAE	fail
load_leb_ok:
	SHRL	$3, AX
	MOVB	AL, -1(R8)(R9*1)
	ORQ	$1, R13
	MOVQ	DX, SI
	JMP	loop

op_store:
	MOVQ	96(R15), CX
	TESTQ	CX, CX
	JZ	fail
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVQ	136(R15), CX
	MOVBLZX	(CX)(AX*1), AX
	MOVL	AX, CX
	ANDL	$3, CX
	CMPB	1(SI), CL
	JA	fail
	MOVQ	R9, CX
	SUBQ	R10, CX
	CMPQ	CX, $2
	JL	fail
	SHRL	$3, AX
	CMPB	-1(R8)(R9*1), AL
	JNE	fail
	MOVQ	96(R15), CX
	CMPB	-2(R8)(R9*1), CL
	JNE	fail
	TESTB	$0x80, 2(SI)
	JNZ	store_leb_slow
	SUBQ	$2, R9
	ORQ	$1, R13
	MOVQ	DX, SI
	JMP	loop

store_leb_slow:
	LEAQ	4(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 3(SI)
	JZ	store_leb_ok
	LEAQ	5(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 4(SI)
	JZ	store_leb_ok
	LEAQ	6(SI), DX
	CMPQ	DX, DI
	JA	fail
	TESTB	$0x80, 5(SI)
	JZ	store_leb_ok
	LEAQ	7(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPB	6(SI), $0x10
	JAE	fail
store_leb_ok:
	SUBQ	$2, R9
	ORQ	$1, R13
	MOVQ	DX, SI
	JMP	loop

op_br:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX		// depth
	TESTB	$0x80, AL
	JNZ	fail
	CMPQ	AX, R12
	JAE	fail
	MOVQ	R12, CX
	DECQ	CX
	SUBQ	AX, CX			// targetIdx
	MOVQ	(R11)(CX*8), AX		// target frame
	MOVQ	AX, CX
	SHRQ	$16, CX
	ANDL	$7, CX			// kind
	CMPL	CX, $2			// loop -> 0
	JE	br_void
	SHRQ	$19, AX
	ANDL	$7, AX			// outEff
	TESTL	AX, AX
	JZ	br_void
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), AL
	JNE	fail
br_void:
	MOVQ	R10, R9			// sp = relHeight
	MOVL	$1, BX			// topUnreach = 1
	ORQ	$(1<<22), -8(R11)(R12*8)
	ORQ	$4, R13
	MOVQ	DX, SI
	JMP	loop

op_br_if:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX		// depth
	TESTB	$0x80, AL
	JNZ	fail
	CMPQ	AX, R12
	JAE	fail
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), $1	// cond == i32
	JNE	fail
	MOVQ	R12, CX
	DECQ	CX
	SUBQ	AX, CX
	MOVQ	(R11)(CX*8), AX
	MOVQ	AX, CX
	SHRQ	$16, CX
	ANDL	$7, CX
	CMPL	CX, $2
	JE	br_if_ok
	SHRQ	$19, AX
	ANDL	$7, AX
	TESTL	AX, AX
	JZ	br_if_ok
	LEAQ	-1(R9), CX
	CMPQ	CX, R10
	JLE	fail
	CMPB	-2(R8)(R9*1), AL
	JNE	fail
br_if_ok:
	DECQ	R9
	ORQ	$4, R13
	MOVQ	DX, SI
	JMP	loop

op_block:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPQ	R12, $64
	JAE	fail
	MOVBLZX	1(SI), CX		// blocktype byte
	XORL	AX, AX			// will hold outEff in low bits; wait: save opcode!
	MOVBLZX	(SI), AX		// reload opcode (0x02, 0x03, 0x04)
	CMPB	CL, $0x40
	JE	blk_bt_void
	CMPB	CL, $0x7f
	JE	blk_bt_i32
	CMPB	CL, $0x7e
	JE	blk_bt_i64
	CMPB	CL, $0x7d
	JE	blk_bt_f32
	CMPB	CL, $0x7c
	JNE	fail
	MOVL	$4, CX
	JMP	blk_bt_ok
blk_bt_void:
	XORL	CX, CX
	JMP	blk_bt_ok
blk_bt_i32:
	MOVL	$1, CX
	JMP	blk_bt_ok
blk_bt_i64:
	MOVL	$2, CX
	JMP	blk_bt_ok
blk_bt_f32:
	MOVL	$3, CX
blk_bt_ok:
	// AX = opcode (2=block, 3=loop, 4=if), CX = outEff (0..4)
	DECL	AX			// kind = opcode - 1 (1=block, 2=loop, 3=if)
	CMPL	AX, $3
	JNE	blk_not_if
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), $1
	JNE	fail
	DECQ	R9
	JMP	blk_push
blk_not_if:
	CMPL	AX, $2
	JNE	blk_push
	ORQ	$8, R13			// HasLoop
blk_push:
	SHLQ	$16, AX
	SHLQ	$19, CX
	ORQ	CX, AX
	ORQ	R9, AX
	MOVQ	AX, (R11)(R12*8)
	INCQ	R12
	MOVQ	R9, R10			// relHeight = sp
	XORL	BX, BX			// topUnreach = 0
	ORQ	$4, R13			// HasControl
	MOVQ	DX, SI
	JMP	loop

op_else:
	MOVQ	-8(R11)(R12*8), AX	// top frame
	MOVQ	AX, CX
	SHRQ	$16, CX
	ANDL	$7, CX
	CMPL	CX, $3			// must be if
	JNE	fail
	TESTQ	$(1<<23), AX		// must not have seen else
	JNZ	fail
	TESTQ	BX, BX
	JNZ	else_ok
	MOVQ	AX, CX
	SHRQ	$19, CX
	ANDL	$7, CX			// outEff
	TESTL	CX, CX
	JNZ	else_has_out
	CMPQ	R9, R10
	JNE	fail
	JMP	else_ok
else_has_out:
	LEAQ	1(R10), DX
	CMPQ	R9, DX
	JNE	fail
	CMPB	(R8)(R10*1), CL
	JNE	fail
else_ok:
	ANDQ	$~(1<<22), AX
	ORQ	$(1<<23), AX
	MOVQ	AX, -8(R11)(R12*8)
	MOVQ	R10, R9
	XORL	BX, BX
	INCQ	SI
	JMP	loop

op_end:
	MOVQ	-8(R11)(R12*8), AX	// top frame
	MOVQ	AX, CX
	SHRQ	$19, CX
	ANDL	$7, CX			// outEff
	MOVQ	AX, DX
	SHRQ	$16, DX
	ANDL	$7, DX			// kind
	CMPL	DX, $3
	JNE	end_if_ok
	TESTQ	$(1<<23), AX
	JNZ	end_if_ok
	TESTL	CX, CX
	JNZ	fail
end_if_ok:
	TESTQ	BX, BX
	JNZ	end_unreach
	TESTL	CX, CX
	JNZ	end_has_out
	CMPQ	R9, R10
	JNE	fail
	JMP	end_pop
end_has_out:
	LEAQ	1(R10), DX
	CMPQ	R9, DX
	JNE	fail
	CMPB	(R8)(R10*1), CL
	JNE	fail
	JMP	end_pop
end_unreach:
	MOVQ	R10, R9
	TESTL	CX, CX
	JZ	end_pop
	CMPQ	R9, $256
	JAE	fail
	MOVB	CL, (R8)(R9*1)
	INCQ	R9
end_pop:
	INCQ	SI
	DECQ	R12
	JZ	end_func
	MOVQ	-8(R11)(R12*8), AX	// parent frame
	MOVQ	AX, R10
	ANDL	$0xffff, R10		// relHeight
	MOVQ	AX, BX
	SHRQ	$22, BX
	ANDL	$1, BX			// topUnreach
	JMP	loop

end_func:
	CMPQ	SI, DI
	JNE	fail
	MOVQ	R13, 144(R15)
	MOVQ	$1, 152(R15)
	RET

op_global:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), CX		// gidx
	TESTB	$0x80, CL
	JNZ	global_leb2
global_idx_ok:
	CMPQ	CX, 56(R15)		// gidx >= globalsLen
	JAE	fail
	MOVQ	48(R15), AX		// globalsPtr
	MOVBLZX	(AX)(CX*1), CX		// entry = eff | (mut<<3)
	TESTL	CX, CX
	JZ	fail
	MOVL	CX, AX
	ANDL	$7, AX			// eff
	CMPB	(SI), $0x23		// global.get?
	JNE	op_global_set
	CMPQ	R9, $256
	JAE	fail
	MOVB	AL, (R8)(R9*1)
	INCQ	R9
	ORQ	$16, R13
	MOVQ	DX, SI
	JMP	loop
global_leb2:
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), AX
	TESTB	$0x80, AL
	JNZ	fail
	ANDL	$0x7f, CX
	SHLL	$7, AX
	ORL	AX, CX
	JMP	global_idx_ok
op_global_set:
	TESTB	$8, CL			// must be mutable
	JZ	fail
	CMPQ	R9, R10
	JLE	fail
	DECQ	R9
	CMPB	(R8)(R9*1), AL
	JNE	fail
	ORQ	$16, R13
	MOVQ	DX, SI
	JMP	loop

op_call:
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	TESTB	$0x80, AL
	JZ	call_idx_ok
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), CX
	TESTB	$0x80, CL
	JNZ	fail
	ANDL	$0x7f, AX
	SHLL	$7, CX
	ORL	CX, AX
call_idx_ok:
	CMPQ	AX, 72(R15)		// idx >= funcSigsLen
	JAE	fail
	MOVQ	64(R15), CX		// funcSigsPtr
	MOVQ	(CX)(AX*8), AX		// sig (uint64)
	TESTQ	AX, AX
	JZ	fail
	ORQ	$32, R13		// HasDirectCall | MayCollect
call_apply_sig:
	// AX = sig (uint64), DX = next curPtr
	MOVQ	AX, CX
	ANDL	$31, CX			// nParams (0..16)
	MOVQ	R9, SI			// temp: sp (will be overwritten by DX on success)
	SUBQ	R10, SI			// sp - relHeight
	CMPQ	SI, CX
	JL	fail
	SUBQ	CX, R9			// sp = pBase = sp - nParams
	TESTL	CX, CX
	JZ	call_params_done
	MOVQ	AX, SI
	SHRQ	$9, SI			// param bits
	MOVQ	R9, BX			// cursor = pBase (BX was 0 since not unreachable!)
call_param_loop:
	MOVL	SI, CX
	ANDL	$7, CX
	CMPB	(R8)(BX*1), CL
	JNE	fail
	SHRQ	$3, SI
	INCQ	BX
	MOVQ	AX, CX
	ANDL	$31, CX
	ADDQ	R9, CX			// pBase + nParams
	CMPQ	BX, CX
	JB	call_param_loop
	XORL	BX, BX			// restore BX = 0 (topUnreach)
call_params_done:
	SHRQ	$5, AX
	ANDL	$7, AX			// resEff
	TESTL	AX, AX
	JZ	call_void
	CMPQ	R9, $256
	JAE	fail
	MOVB	AL, (R8)(R9*1)
	INCQ	R9
call_void:
	MOVQ	DX, SI
	JMP	loop

op_misc:
	CMPB	AL, $0x01		// nop
	JNE	misc_drop
	INCQ	SI
	JMP	loop
misc_drop:
	CMPB	AL, $0x1a		// drop
	JNE	misc_select
	CMPQ	R9, R10
	JLE	fail
	DECQ	R9
	INCQ	SI
	JMP	loop
misc_select:
	CMPB	AL, $0x1b		// select
	JNE	misc_f32
	MOVQ	R9, DX
	SUBQ	R10, DX
	CMPQ	DX, $3
	JL	fail
	CMPB	-1(R8)(R9*1), $1
	JNE	fail
	MOVBLZX	-2(R8)(R9*1), CX
	CMPB	-3(R8)(R9*1), CL
	JNE	fail
	SUBQ	$2, R9
	INCQ	SI
	JMP	loop
misc_f32:
	CMPB	AL, $0x43
	JNE	misc_f64
	CMPQ	R9, $256
	JAE	fail
	LEAQ	5(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVB	$3, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop
misc_f64:
	CMPB	AL, $0x44
	JNE	misc_return
	CMPQ	R9, $256
	JAE	fail
	LEAQ	9(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVB	$4, (R8)(R9*1)
	INCQ	R9
	MOVQ	DX, SI
	JMP	loop
misc_return:
	CMPB	AL, $0x0f		// return
	JNE	misc_unreach
	MOVQ	(R11), AX		// cbuf[0]
	SHRQ	$19, AX
	ANDL	$7, AX
	TESTL	AX, AX
	JZ	ret_void
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), AL
	JNE	fail
ret_void:
	MOVQ	R10, R9
	MOVL	$1, BX
	ORQ	$(1<<22), -8(R11)(R12*8)
	ORQ	$4, R13
	INCQ	SI
	JMP	loop
misc_unreach:
	CMPB	AL, $0x00		// unreachable
	JNE	misc_br_table
	MOVQ	R10, R9
	MOVL	$1, BX
	ORQ	$(1<<22), -8(R11)(R12*8)
	ORQ	$4, R13
	INCQ	SI
	JMP	loop

misc_br_table:
	CMPB	AL, $0x0e		// br_table
	JNE	misc_call_indirect
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), $1
	JNE	fail
	DECQ	R9
	LEAQ	1(SI), DX
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), CX		// count
	INCQ	DX
	TESTB	$0x80, CL
	JZ	bt_cnt_ok
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX
	TESTB	$0x80, AL
	JNZ	fail
	INCQ	DX
	ANDL	$0x7f, CX
	SHLL	$7, AX
	ORL	AX, CX
bt_cnt_ok:
	// First target -> wantEff in BX (BX was 0)
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX
	TESTB	$0x80, AL
	JNZ	fail
	INCQ	DX
	CMPQ	AX, R12
	JAE	fail
	MOVQ	R12, SI
	DECQ	SI
	SUBQ	AX, SI
	MOVQ	(R11)(SI*8), AX
	XORL	BX, BX			// wantEff = 0
	MOVQ	AX, SI
	SHRQ	$16, SI
	ANDL	$7, SI
	CMPL	SI, $2
	JE	bt_first_ok
	MOVQ	AX, BX
	SHRQ	$19, BX
	ANDL	$7, BX
bt_first_ok:
	TESTL	CX, CX
	JZ	bt_targets_done
bt_target_loop:
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX
	TESTB	$0x80, AL
	JNZ	fail
	INCQ	DX
	CMPQ	AX, R12
	JAE	fail
	MOVQ	R12, SI
	DECQ	SI
	SUBQ	AX, SI
	MOVQ	(R11)(SI*8), AX
	MOVQ	AX, SI
	SHRQ	$16, SI
	ANDL	$7, SI
	CMPL	SI, $2
	JE	bt_loop_zero
	SHRQ	$19, AX
	ANDL	$7, AX
	JMP	bt_cmp_eff
bt_loop_zero:
	XORL	AX, AX
bt_cmp_eff:
	CMPL	AX, BX
	JNE	fail
	DECL	CX
	JNZ	bt_target_loop
bt_targets_done:
	TESTL	BX, BX
	JZ	br_void
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), BL
	JNE	fail
	JMP	br_void

misc_call_indirect:
	CMPB	AL, $0x11		// call_indirect
	JNE	misc_mem_size
	CMPQ	112(R15), $0		// table0FuncRef
	JE	fail
	LEAQ	1(SI), DX
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), AX		// typeIdx
	INCQ	DX
	TESTB	$0x80, AL
	JZ	ci_type_ok
	CMPQ	DX, DI
	JAE	fail
	MOVBLZX	(DX), CX
	TESTB	$0x80, CL
	JNZ	fail
	INCQ	DX
	ANDL	$0x7f, AX
	SHLL	$7, CX
	ORL	CX, AX
ci_type_ok:
	CMPQ	DX, DI
	JAE	fail
	CMPB	(DX), $0		// tableIdx must be 0
	JNE	fail
	INCQ	DX
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), $1	// table index == i32
	JNE	fail
	DECQ	R9
	CMPQ	AX, 88(R15)		// typeIdx >= typeSigsLen
	JAE	fail
	MOVQ	80(R15), CX		// typeSigsPtr
	MOVQ	(CX)(AX*8), AX		// sig (uint64)
	TESTQ	AX, AX
	JZ	fail
	ORQ	$512, R13		// HasIndirectCall | TouchesTable | MayCollect
	JMP	call_apply_sig

misc_mem_size:
	CMPB	AL, $0x3f		// memory.size
	JNE	misc_mem_grow
	MOVQ	96(R15), CX
	TESTQ	CX, CX
	JZ	fail
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPB	1(SI), $0
	JNE	fail
	CMPQ	R9, $256
	JAE	fail
	MOVB	CL, (R8)(R9*1)
	INCQ	R9
	ORQ	$1, R13
	MOVQ	DX, SI
	JMP	loop

misc_mem_grow:
	CMPB	AL, $0x40		// memory.grow
	JNE	misc_fc
	MOVQ	96(R15), CX
	TESTQ	CX, CX
	JZ	fail
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPB	1(SI), $0
	JNE	fail
	CMPQ	R9, R10
	JLE	fail
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	ORQ	$65, R13
	MOVQ	DX, SI
	JMP	loop

misc_fc:
	CMPB	AL, $0xfc
	JNE	fail
	LEAQ	2(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	1(SI), AX
	CMPB	AL, $8
	JB	fc_trunc_sat
	CMPB	AL, $10
	JE	fc_mem_copy
	CMPB	AL, $11
	JNE	fail
	// 0xfc 0x0b 0x00: memory.fill
	MOVQ	96(R15), CX
	TESTQ	CX, CX
	JZ	fail
	LEAQ	3(SI), DX
	CMPQ	DX, DI
	JA	fail
	CMPB	2(SI), $0
	JNE	fail
	MOVQ	R9, AX
	SUBQ	R10, AX
	CMPQ	AX, $3
	JL	fail
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	CMPB	-2(R8)(R9*1), $1
	JNE	fail
	CMPB	-3(R8)(R9*1), CL
	JNE	fail
	SUBQ	$3, R9
	ORQ	$257, R13
	MOVQ	DX, SI
	JMP	loop

fc_mem_copy:
	// 0xfc 0x0a 0x00 0x00: memory.copy
	MOVQ	96(R15), CX
	TESTQ	CX, CX
	JZ	fail
	LEAQ	4(SI), DX
	CMPQ	DX, DI
	JA	fail
	MOVBLZX	2(SI), AX
	ORB	3(SI), AL
	JNZ	fail
	MOVQ	R9, AX
	SUBQ	R10, AX
	CMPQ	AX, $3
	JL	fail
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	CMPB	-2(R8)(R9*1), CL
	JNE	fail
	CMPB	-3(R8)(R9*1), CL
	JNE	fail
	SUBQ	$3, R9
	ORQ	$257, R13
	MOVQ	DX, SI
	JMP	loop

fc_trunc_sat:
	CMPQ	R9, R10
	JLE	fail
	MOVL	AX, CX
	SHRL	$1, CX
	ANDL	$1, CX
	ADDL	$3, CX
	CMPB	-1(R8)(R9*1), CL
	JNE	fail
	SHRL	$2, AX
	ANDL	$1, AX
	INCL	AX
	MOVB	AL, -1(R8)(R9*1)
	ORQ	$128, R13
	MOVQ	DX, SI
	JMP	loop

fail:
	MOVQ	$0, 152(R15)
	RET
