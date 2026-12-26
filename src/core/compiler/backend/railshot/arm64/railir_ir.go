// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"errors"
	"os"
	"sync"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

var railIREnabled = os.Getenv("WAGO_ARM64_NO_RAILIR") != "1"

var errRailIRFallback = errors.New("railir: fallback to level 1")

const (
	railIRMaxNodes  = 60000
	railIRMaxBlocks = 8192
	railIRMaxLocals = 1024
	railIRNoVal     = uint16(0xFFFF)
	railIRNoBlock   = uint16(0xFFFF)
	railIRNoSlot    = int16(-1)
)

type irOp uint8

const (
	irNop           irOp = iota
	irParam              // imm32 = param index
	irPhi                // arg0 = phi index in fn.phis
	irCopy               // arg0 = source ValueID (for live-range splitting at loop exits)
	irHostBase           // arg0 = i32 guest addr -> X26 + UXTW(addr) (mtI64, hoisted out of call-free loops)
	irHostConstBase      // imm32 = guest const offset -> X26 + uint64(imm32) (mtI64, hoisted table base)
	irSpillGap           // arg0 = source ValueID -> store to dedicated gap slot imm32 (outer-loop use-gap split)
	irReloadGap          // imm32 = dedicated gap slot -> load into physReg/homeSlot (outer-loop use-gap split)
	irConstI32           // imm64 = int32 value
	irConstI64           // imm64 = int64 value
	irConstF32           // imm64 = float32 bits
	irConstF64           // imm64 = float64 bits

	// Integer unary
	irI32Eqz
	irI64Eqz
	irI32Clz
	irI32Ctz
	irI32Popcnt
	irI32Bswap
	irI64Clz
	irI64Ctz
	irI64Popcnt
	irPrefixXor // 32-bit / 64-bit inclusive prefix-XOR: PMULL(x, ~0ULL) when FEAT_PMULL available

	// Integer binary
	irI32Add
	irI32Sub
	irI32Mul
	irI32Umulh // (uint64(uint32(arg0)) * uint64(uint32(arg1))) >> (32 + sub)
	irI32Smulh // int32((int64(int32(arg0)) * int64(int32(arg1))) >> (32 + sub))
	irI32DivS
	irI32DivU
	irI32RemS
	irI32RemU
	irI32MulDivCheck // i32.eq/ne(i32.div_s(i32.mul(arg0, arg1), arg0), arg1); sub: bit0=invert, bit1=divisorNonZero
	irI32And
	irI32Or
	irI32Xor
	irI32Shl
	irI32ShrS
	irI32ShrU
	irI32Rotl
	irI32Rotr

	irI64Add
	irI64Sub
	irI64Mul
	irI64Umulh
	irI64Smulh
	irI64DivS
	irI64DivU
	irI64RemS
	irI64RemU
	irI64MulDivCheck // i64.eq/ne(i64.div_s(i64.mul(arg0, arg1), arg0), arg1); sub: bit0=invert, bit1=divisorNonZero
	irI64And
	irI64Or
	irI64Xor
	irI64Shl
	irI64ShrS
	irI64ShrU
	irI64Rotl
	irI64Rotr

	// Integer compares (result mtI32)
	irI32Eq
	irI32Ne
	irI32LtS
	irI32LtU
	irI32GtS
	irI32GtU
	irI32LeS
	irI32LeU
	irI32GeS
	irI32GeU

	irI64Eq
	irI64Ne
	irI64LtS
	irI64LtU
	irI64GtS
	irI64GtU
	irI64LeS
	irI64LeU
	irI64GeS
	irI64GeU

	// Float unary
	irF32Abs
	irF32Neg
	irF32Ceil
	irF32Floor
	irF32Trunc
	irF32Nearest
	irF32Sqrt

	irF64Abs
	irF64Neg
	irF64Ceil
	irF64Floor
	irF64Trunc
	irF64Nearest
	irF64Sqrt

	// Float binary
	irF32Add
	irF32Sub
	irF32Mul
	irF32Div
	irF32Min
	irF32Max
	irF32Copysign

	irF64Add
	irF64Sub
	irF64Mul
	irF64Div
	irF64Min
	irF64Max
	irF64Copysign

	// Float compares (result mtI32)
	irF32Eq
	irF32Ne
	irF32Lt
	irF32Gt
	irF32Le
	irF32Ge

	irF64Eq
	irF64Ne
	irF64Lt
	irF64Gt
	irF64Le
	irF64Ge

	// Conversions
	irI32WrapI64
	irI64ExtendI32S
	irI64ExtendI32U
	irI32Extend8S
	irI32Extend16S
	irI64Extend8S
	irI64Extend16S
	irI64Extend32S
	irI32TruncF32S
	irI32TruncF32U
	irI32TruncF64S
	irI32TruncF64U
	irI64TruncF32S
	irI64TruncF32U
	irI64TruncF64S
	irI64TruncF64U
	irI32TruncSatF32S
	irI32TruncSatF32U
	irI32TruncSatF64S
	irI32TruncSatF64U
	irI64TruncSatF32S
	irI64TruncSatF32U
	irI64TruncSatF64S
	irI64TruncSatF64U
	irF32ConvertI32S
	irF32ConvertI32U
	irF32ConvertI64S
	irF32ConvertI64U
	irF32DemoteF64
	irF64ConvertI32S
	irF64ConvertI32U
	irF64ConvertI64S
	irF64ConvertI64U
	irF64PromoteF32
	irI32ReinterpretF32
	irI64ReinterpretF64
	irF32ReinterpretI32
	irF64ReinterpretI64

	// Select: arg0=trueVal, arg1=falseVal, arg2=cond
	irSelect

	// Globals & memory
	irGlobalGet // imm32 = globalIdx
	irGlobalSet // arg0 = val, imm32 = globalIdx
	irMemSize   // result mtI32
	irMemGrow   // arg0=delta(mtI32), result mtI32
	irLoad      // arg0 = addr, imm32 = offset, flags = load kind
	irStore     // arg0 = addr, arg1 = val, imm32 = offset, flags = store kind
	irMemCopy   // arg0 = dst, arg1 = src, arg2 = count (memory 0)
	irMemFill   // arg0 = dst, arg1 = val, arg2 = count (memory 0)

	// Calls
	irCall         // imm32 = localCalleeIdx, arg0 = argStart in extraArgs, arg1 = argCount
	irCallIndirect // imm32 = typeIdx, arg0 = argStart in extraArgs (last is tableIdx), arg1 = argCount+1, flags = tableIdx

	// Trap
	irUnreachable

	// v6 WasmGC non-allocating ops (zero GC safepoints, X19 = CAGE_BASE)
	irGCV6Decode      // arg0 = ref (mtI64) -> CAGE_BASE + (ref << 2), pure!
	irGCV6AsNonNull   // arg0 = ref (mtI64) -> traps null if 0, returns ref
	irGCV6ArrayLen    // arg0 = decodedAddr (mtI64) -> LDR W, [addr, #4] (mtI32)
	irGCV6BoundsCheck // arg0 = idx (mtI32), arg1 = len (mtI32) -> CMP idx, len; B.HS trap
	irGCV6StructGet   // arg0 = decodedAddr (mtI64), imm32 = byteOff, sub = irMemKind
	irGCV6StructSet   // arg0 = addr (mtI64), arg1 = val, imm32 = byteOff, sub = irMemKind
	irGCV6ArrayLoad   // arg0 = payloadAddr (mtI64), arg1 = idx (mtI32), sub = irMemKind
	irGCV6ElemAddr    // arg0 = payloadAddr (mtI64), arg1 = idx (mtI32), sub = shift -> pure!
	irGCV6RefTest     // arg0 = ref (mtI64), imm32 = typeIdx, sub = bit0:nullable -> mtI32 (pure!)
	irGCV6RefCast     // arg0 = ref (mtI64), imm32 = typeIdx, sub = bit0:nullable -> mtI64 (traps cast fail)
	irGCV6TypeHeader  // imm32 = typeIdx -> mtI32 expected v6 object HeaderWord (pure, LICM-hoistable!)
	irGCV6StructAlloc // imm32 = typeIdx, sub = bit0:zeroFields | bit1:ptrFree -> mtI64 WasmRef (nursery bump + cold slow)
	irGCV6ArrayAlloc  // arg0 = len (mtI32), imm32 = typeIdx, imm64 = elemSize, sub = bit0:zeroElems | bit1:ptrFree | bit2:uniformInit -> mtI64 WasmRef
	irGCV6RefFunc     // imm32 = funcIdx -> mtI64 TableEntry* (pure, untraced)

	// Wasm v128 SIMD ops (all pure, result in mtV128 or scalar bank)
	irConstV128   // imm32 = index into fn.v128Consts ([2]uint64), typ = mtV128 (0 args)
	irV128Unary   // arg0, imm32 = Wasm 0xfd sub-opcode, sub = lane (for extract_lane) (1 arg)
	irV128Binary  // arg0, arg1, imm32 = Wasm 0xfd sub-opcode, sub = lane or flags (2 args)
	irV128Ternary // arg0, arg1, arg2, imm32 = Wasm 0xfd sub-opcode (3 args)
	irConstLUT32   // PC-relative constant i32 lookup table: arg0=idx, imm32=lutIdx (clamps >=count to count)
	irMemScanI32   // NEON contiguous i32 array search: arg0=rhsA?, arg1=rhsB?, arg2=base?, imm32=scanIdx
	irMemVecAddI32 // NEON contiguous i32 array add: arg0=base?, arg1=delta?, imm32=vecAddIdx
)

// Load/store sub-kinds encoded in irNode.sub.
const (
	irMemI32             uint8 = 0  // 4B
	irMemI64             uint8 = 1  // 8B
	irMemF32             uint8 = 2  // 4B float
	irMemF64             uint8 = 3  // 8B float
	irMemI8S             uint8 = 4  // 1B signed
	irMemI8U             uint8 = 5  // 1B unsigned
	irMemI16S            uint8 = 6  // 2B signed
	irMemI16U            uint8 = 7  // 2B unsigned
	irMemI32S            uint8 = 8  // 4B signed -> i64
	irMemI32U            uint8 = 9  // 4B unsigned -> i64
	irMemV128            uint8 = 10 // 16B v128.load / v128.store
	irMemV128Load8x8S    uint8 = 11 // 8B -> i16x8 signed extend
	irMemV128Load8x8U    uint8 = 12 // 8B -> i16x8 unsigned extend
	irMemV128Load16x4S   uint8 = 13 // 8B -> i32x4 signed extend
	irMemV128Load16x4U   uint8 = 14 // 8B -> i32x4 unsigned extend
	irMemV128Load32x2S   uint8 = 15 // 8B -> i64x2 signed extend
	irMemV128Load32x2U   uint8 = 16 // 8B -> i64x2 unsigned extend
	irMemV128Load8Splat  uint8 = 17 // 1B -> v128 splat
	irMemV128Load16Splat uint8 = 18 // 2B -> v128 splat
	irMemV128Load32Splat uint8 = 19 // 4B -> v128 splat
	irMemV128Load64Splat uint8 = 20 // 8B -> v128 splat
	irMemV128Load32Zero  uint8 = 21 // 4B -> v128 zero-ext
	irMemV128Load64Zero  uint8 = 22 // 8B -> v128 zero-ext
	// Flags OR'd into irNode.sub for hoisted host bases and scaled indexing.
	irMemHostBaseFlag   uint8 = 0x80 // arg0 is irHostBase (X26 + UXTW(addr)), imm32 is disp
	irMemConstBaseFlag  uint8 = 0x40 // arg2 is irHostConstBase (X26 + offset), arg0 is i32 index
	irMemScaledIdxFlag  uint8 = 0x20 // arg0 is unshifted index (KnownLZ >= log2(size)), use UXTW #s
	irMemRefBarrierFlag uint8 = 0x20 // irGCV6StructSet stores a traced WasmRef (emit SATB + dual-bit card barrier)
	irMemFlagMask       uint8 = 0xE0
	irAluNeedOF         uint8 = 1 // on irI32Add/Sub/irI64Add/Sub: must set NZCV overflow flag (ADDS/SUBS) for termOvf
)

func irIsFPBank(t machineType) bool {
	return t == mtF32 || t == mtF64 || t == mtV128
}

func irIsV128CondOp(nd *irNode) bool {
	if nd.op != irV128Unary {
		return false
	}
	switch nd.imm32 {
	case 83, 99, 131, 163, 195: // v128.any_true, i8x16/i16x8/i32x4/i64x2.all_true
		return true
	}
	return false
}

func (op irOp) isPure() bool {
	switch op {
	case irGlobalSet, irStore, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irCall, irCallIndirect, irUnreachable,
		irSpillGap, irReloadGap,
		irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI32MulDivCheck,
		irI64DivS, irI64DivU, irI64RemS, irI64RemU, irI64MulDivCheck,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irLoad, irGlobalGet, irMemSize, irMemGrow,
		irGCV6AsNonNull, irGCV6ArrayLen, irGCV6BoundsCheck, irGCV6StructGet, irGCV6StructSet, irGCV6ArrayLoad, irGCV6RefCast, irGCV6StructAlloc, irGCV6ArrayAlloc:
		return false
	default:
		return true
	}
}

func (op irOp) isConst() bool {
	return op >= irConstI32 && op <= irConstF64
}

func (op irOp) isCompare() bool {
	return (op >= irI32Eq && op <= irI64GeU) || (op >= irF32Eq && op <= irF64Ge) || op == irI32Eqz || op == irI64Eqz
}

func (op irOp) hasResult() bool {
	switch op {
	case irNop, irGlobalSet, irStore, irMemCopy, irMemFill, irMemVecAddI32, irUnreachable, irSpillGap, irGCV6StructSet, irGCV6BoundsCheck:
		return false
	default:
		return true
	}
}

// visitNodeArgs invokes fn on a pointer to every ValueID operand of non-const, non-phi node nd.
func (f *irFunc) visitNodeArgs(nd *irNode, fn func(*uint16)) {
	switch nd.op {
	case irCall, irCallIndirect:
		for k := uint16(0); k < nd.arg1; k++ {
			fn(&f.extraArgs[nd.arg0+k])
		}
	case irSelect, irMemCopy, irMemFill, irV128Ternary:
		fn(&nd.arg0)
		fn(&nd.arg1)
		fn(&nd.arg2)
	case irMemScanI32:
		if nd.arg0 != railIRNoVal {
			fn(&nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(&nd.arg1)
		}
		if nd.arg2 != railIRNoVal {
			fn(&nd.arg2)
		}
	case irMemVecAddI32:
		if nd.arg0 != railIRNoVal {
			fn(&nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(&nd.arg1)
		}
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi, irGCV6RefFunc, irGCV6TypeHeader:
	case irLoad:
		fn(&nd.arg0)
		if nd.sub&irMemConstBaseFlag != 0 {
			fn(&nd.arg2)
		}
	case irStore:
		fn(&nd.arg0)
		fn(&nd.arg1)
		if nd.sub&irMemConstBaseFlag != 0 {
			fn(&nd.arg2)
		}
	case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
		irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
		irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
		irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
		irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6StructGet, irGCV6RefTest:
		fn(&nd.arg0)
	case irGCV6StructAlloc:
		if nd.arg0 != railIRNoVal {
			fn(&nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(&nd.arg1)
		}
	default:
		fn(&nd.arg0)
		if nd.arg1 != railIRNoVal {
			fn(&nd.arg1)
		}
	}
}

// nodeArgs returns the ValueID operands of non-const, non-phi node nd without
// allocating closures or escaping stack buffers. For calls it returns extra;
// otherwise it returns up to 3 operands by value in args[:n].
func (f *irFunc) nodeArgs(nd *irNode) (args [3]uint16, n int, extra []uint16) {
	switch nd.op {
	case irCall, irCallIndirect:
		return args, 0, f.extraArgs[nd.arg0 : nd.arg0+nd.arg1]
	case irSelect, irMemCopy, irMemFill, irV128Ternary:
		args[0] = nd.arg0
		args[1] = nd.arg1
		args[2] = nd.arg2
		return args, 3, nil
	case irMemScanI32:
		if nd.arg0 != railIRNoVal {
			args[n] = nd.arg0
			n++
		}
		if nd.arg1 != railIRNoVal {
			args[n] = nd.arg1
			n++
		}
		if nd.arg2 != railIRNoVal {
			args[n] = nd.arg2
			n++
		}
		return args, n, nil
	case irMemVecAddI32:
		if nd.arg0 != railIRNoVal {
			args[n] = nd.arg0
			n++
		}
		if nd.arg1 != railIRNoVal {
			args[n] = nd.arg1
			n++
		}
		return args, n, nil
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi, irGCV6RefFunc, irGCV6TypeHeader:
		return args, 0, nil
	case irLoad:
		args[0] = nd.arg0
		if nd.sub&irMemConstBaseFlag != 0 {
			args[1] = nd.arg2
			return args, 2, nil
		}
		return args, 1, nil
	case irStore:
		args[0] = nd.arg0
		args[1] = nd.arg1
		if nd.sub&irMemConstBaseFlag != 0 {
			args[2] = nd.arg2
			return args, 3, nil
		}
		return args, 2, nil
	case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
		irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
		irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
		irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
		irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6StructGet, irGCV6RefTest:
		args[0] = nd.arg0
		return args, 1, nil
	case irGCV6StructAlloc:
		if nd.arg0 != railIRNoVal {
			args[n] = nd.arg0
			n++
		}
		if nd.arg1 != railIRNoVal {
			args[n] = nd.arg1
			n++
		}
		return args, n, nil
	default:
		args[0] = nd.arg0
		if nd.arg1 != railIRNoVal {
			args[1] = nd.arg1
			return args, 2, nil
		}
		return args, 1, nil
	}
}

// forEachNodeArg invokes fn on every ValueID operand referenced by non-const, non-phi node nd.
func (f *irFunc) forEachNodeArg(nd *irNode, fn func(uint16)) {
	switch nd.op {
	case irCall, irCallIndirect:
		for k := uint16(0); k < nd.arg1; k++ {
			fn(f.extraArgs[nd.arg0+k])
		}
	case irSelect, irMemCopy, irMemFill, irV128Ternary:
		fn(nd.arg0)
		fn(nd.arg1)
		fn(nd.arg2)
	case irMemScanI32:
		if nd.arg0 != railIRNoVal {
			fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(nd.arg1)
		}
		if nd.arg2 != railIRNoVal {
			fn(nd.arg2)
		}
	case irMemVecAddI32:
		if nd.arg0 != railIRNoVal {
			fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(nd.arg1)
		}
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi, irGCV6RefFunc, irGCV6TypeHeader:
	case irLoad:
		fn(nd.arg0)
		if nd.sub&irMemConstBaseFlag != 0 {
			fn(nd.arg2)
		}
	case irStore:
		fn(nd.arg0)
		fn(nd.arg1)
		if nd.sub&irMemConstBaseFlag != 0 {
			fn(nd.arg2)
		}
	case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
		irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
		irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
		irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
		irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6StructGet, irGCV6RefTest:
		fn(nd.arg0)
	case irGCV6StructAlloc:
		if nd.arg0 != railIRNoVal {
			fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			fn(nd.arg1)
		}
	default:
		fn(nd.arg0)
		if nd.arg1 != railIRNoVal {
			fn(nd.arg1)
		}
	}
}

// remapNodeArgs rewrites every ValueID operand of non-const, non-phi node nd via fn.
func (f *irFunc) remapNodeArgs(nd *irNode, fn func(uint16) uint16) {
	switch nd.op {
	case irCall, irCallIndirect:
		for k := uint16(0); k < nd.arg1; k++ {
			f.extraArgs[nd.arg0+k] = fn(f.extraArgs[nd.arg0+k])
		}
	case irSelect, irMemCopy, irMemFill, irV128Ternary:
		nd.arg0 = fn(nd.arg0)
		nd.arg1 = fn(nd.arg1)
		nd.arg2 = fn(nd.arg2)
	case irMemScanI32:
		if nd.arg0 != railIRNoVal {
			nd.arg0 = fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			nd.arg1 = fn(nd.arg1)
		}
		if nd.arg2 != railIRNoVal {
			nd.arg2 = fn(nd.arg2)
		}
	case irMemVecAddI32:
		if nd.arg0 != railIRNoVal {
			nd.arg0 = fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			nd.arg1 = fn(nd.arg1)
		}
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irConstV128, irReloadGap, irUnreachable, irNop, irPhi, irGCV6RefFunc, irGCV6TypeHeader:
	case irLoad:
		nd.arg0 = fn(nd.arg0)
		if nd.sub&irMemConstBaseFlag != 0 {
			nd.arg2 = fn(nd.arg2)
		}
	case irStore:
		nd.arg0 = fn(nd.arg0)
		nd.arg1 = fn(nd.arg1)
		if nd.sub&irMemConstBaseFlag != 0 {
			nd.arg2 = fn(nd.arg2)
		}
	case irCopy, irHostBase, irGlobalSet, irSpillGap, irI32Eqz, irI64Eqz, irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap, irConstLUT32,
		irI64Clz, irI64Ctz, irI64Popcnt, irPrefixXor,
		irF32Abs, irF32Neg, irF32Ceil, irF32Floor, irF32Trunc, irF32Nearest, irF32Sqrt,
		irF64Abs, irF64Neg, irF64Ceil, irF64Floor, irF64Trunc, irF64Nearest, irF64Sqrt,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irI32TruncSatF32S, irI32TruncSatF32U, irI32TruncSatF64S, irI32TruncSatF64U,
		irI64TruncSatF32S, irI64TruncSatF32U, irI64TruncSatF64S, irI64TruncSatF64U,
		irF32ConvertI32S, irF32ConvertI32U, irF32ConvertI64S, irF32ConvertI64U,
		irF32DemoteF64, irF64ConvertI32S, irF64ConvertI32U, irF64ConvertI64S, irF64ConvertI64U,
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64, irV128Unary,
		irGCV6Decode, irGCV6AsNonNull, irGCV6ArrayLen, irGCV6StructGet, irGCV6RefTest:
		nd.arg0 = fn(nd.arg0)
	case irGCV6StructAlloc:
		if nd.arg0 != railIRNoVal {
			nd.arg0 = fn(nd.arg0)
		}
		if nd.arg1 != railIRNoVal {
			nd.arg1 = fn(nd.arg1)
		}
	default:
		nd.arg0 = fn(nd.arg0)
		if nd.arg1 != railIRNoVal {
			nd.arg1 = fn(nd.arg1)
		}
	}
}

type irNode struct {
	op       irOp
	typ      machineType
	sub      uint8  // mem kind or flags
	dead     bool   // marked dead by DCE
	remat    bool   // true if constant is rematerialized at uses (no reg/slot)
	isGCRef  bool   // true if value holds a traced WasmGC WasmRef (for exact stackmaps)
	arg0     uint16 // ValueID or extraArgs start or phiIdx
	arg1     uint16 // ValueID or extraArgs count
	arg2     uint16 // ValueID (for irSelect)
	block    uint16 // owning block ID
	imm32    uint32 // offset / globalIdx / calleeIdx / paramIdx
	imm64    uint64 // constant bits
	physReg  Reg    // allocated physical register (or regNone if spilled/remat)
	refKind  uint8  // 0=unknown, 1=nullable concrete struct/array ref, 2=non-null concrete struct/array ref
	homeSlot int16  // packed spill slot index (>= 0) or railIRNoSlot
	pos      int32  // linear program position assigned for regalloc
}

type irTermKind uint8

const (
	irTermNone    irTermKind = iota
	irTermJump               // unconditional jump to succ0
	irTermBranch             // if cond != 0 -> succ0 else succ1
	irTermBrTable            // switch cond -> extraTargets[targetStart : targetStart+targetCount], default = succ0
	irTermReturn             // return val (or railIRNoVal if void)
	irTermTrap               // unreachable
)

type irPhiDesc struct {
	valID   uint16 // node ID of the irPhi node
	local   uint16 // wasm local index (or 0xFFFF for stack merge)
	typ     machineType
	block   uint16
	inStart uint32 // start in fn.phiInputs
	inCount uint16
	inCap   uint16
}

type irPhiInput struct {
	pred uint16 // predecessor block ID
	val  uint16 // incoming ValueID
}

type irEdgeMove struct {
	dstVal uint16 // destination Phi ValueID
	srcVal uint16 // source ValueID
}

type irBlock struct {
	id         uint16
	loopDepth  uint8
	isLoopHdr  bool
	loopEndBlk uint16 // for loop headers: last block in loop body (inclusive)
	idom       uint16
	preds      []uint16
	nodes      []uint16 // ordered ValueIDs emitted in this block
	phis       []uint16 // ordered ValueIDs of irPhi nodes in this block
	term       irTermKind
	termOvf    bool   // if true on irTermBranch: branch on NZCV.V (B.VS/B.VC) set by termCond
	termCond   uint16 // ValueID for irTermBranch / irTermBrTable / irTermReturn
	succ0      uint16 // true target / jump target / br_table default
	succ1      uint16 // false target (for irTermBranch)
	tableStart uint32 // start in fn.tableTargets
	tableCount uint32
	startPos   int32 // linear regalloc start pos
	endPos     int32 // linear regalloc end pos
	codeOff    int   // emitted ARM64 byte offset
}

type irInterval struct {
	val       uint16
	start     int32
	end       int32
	weight    uint64 // loop-depth-weighted spill cost
	isFloat   bool
	isConst   bool
	crossCall bool
	clobGP    regMask // union of clobbered GP regs across calls inside [start, end]
	clobFP    regMask // union of clobbered FP regs across calls inside [start, end]
	hintReg   Reg
}

type irConstLUT struct {
	start uint32 // start in fn.constLUTVals (length is count+1; entry count is default)
	count uint32 // number of table entries (clamped at count)
}

type irMemScanDesc struct {
	count     uint16 // 4..16 contiguous i32 elements
	offA      uint32 // starting byte offset for array A
	offB      uint32 // starting byte offset for array B (if hasB)
	rhsAConst int32  // used if nd.arg0 == railIRNoVal
	rhsBConst int32  // used if hasB && nd.arg1 == railIRNoVal
	cmpA      irOp   // irI32Eq, irI32Ne, irI32GtS, irI32GeS, irI32LtS, irI32LeS
	cmpB      irOp   // same (if hasB)
	sentinel  int32  // value returned if no lane matches
	startVal  int32  // value for lane 0 (lane k returns startVal + k)
	lastMatch bool   // true: highest matching k; false: lowest matching k
	hasB      bool   // true: predA(A[k]) && predB(B[k])
}

type irMemVecAddDesc struct {
	count      uint16 // >= 4 contiguous i32 elements
	off        uint32 // starting byte offset
	deltaConst int32  // used if nd.arg1 == railIRNoVal
}

type irOpFlags uint16

const (
	irFlagMem irOpFlags = 1 << iota
	irFlagDivRem
	irFlagSelect
	irFlagGlobal
	irFlagFloat
	irFlagI64Mul
	irFlagIntMul
	irFlagShift
	irFlagBitwise
	irFlagBrTable
)

var irOpFlagTable [256]irOpFlags
var irCSEOpKind [256]uint8 // 0=not CSE, 1=non-commutative, 2=commutative

func init() {
	for _, op := range []irOp{irLoad, irStore, irMemCopy, irMemFill} {
		irOpFlagTable[op] |= irFlagMem
	}
	for _, op := range []irOp{irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI64DivS, irI64DivU, irI64RemS, irI64RemU} {
		irOpFlagTable[op] |= irFlagDivRem
	}
	irOpFlagTable[irSelect] |= irFlagSelect
	for _, op := range []irOp{irGlobalGet, irGlobalSet} {
		irOpFlagTable[op] |= irFlagGlobal
	}
	for op := irF32Abs; op <= irF64ReinterpretI64; op++ {
		irOpFlagTable[op] |= irFlagFloat
	}
	irOpFlagTable[irConstF32] |= irFlagFloat
	irOpFlagTable[irConstF64] |= irFlagFloat
	irOpFlagTable[irI64Mul] |= irFlagI64Mul | irFlagIntMul
	irOpFlagTable[irI32Mul] |= irFlagIntMul
	for _, op := range []irOp{irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr} {
		irOpFlagTable[op] |= irFlagShift
	}
	for _, op := range []irOp{irI32And, irI32Or, irI32Xor, irI64And, irI64Or, irI64Xor} {
		irOpFlagTable[op] |= irFlagBitwise
	}
	for _, op := range []irOp{
		irI32Add, irI32And, irI32Or, irI32Xor,
		irI64Add, irI64And, irI64Or, irI64Xor,
		irF32Add, irF32Mul, irF64Add, irF64Mul,
	} {
		irCSEOpKind[op] = 2
	}
	for _, op := range []irOp{
		irI32Sub, irI32Rotl, irI32Rotr,
		irI64Sub, irI64Rotl, irI64Rotr,
		irI32Clz, irI32Ctz, irI32Popcnt, irI32Bswap,
		irI32Umulh, irI32Smulh, irI64Umulh, irI64Smulh,
		irI64Clz, irI64Ctz, irI64Popcnt,
		irI32WrapI64, irI64ExtendI32S, irI64ExtendI32U,
		irI32Extend8S, irI32Extend16S, irI64Extend8S, irI64Extend16S, irI64Extend32S,
		irF32Sub, irF32Div, irF64Sub, irF64Div,
		irF32Abs, irF32Neg, irF32Sqrt, irF64Abs, irF64Neg, irF64Sqrt,
		irHostBase, irHostConstBase, irSelect,
	} {
		irCSEOpKind[op] = 1
	}
}

type irFunc struct {
	nodes          []irNode
	blocks         []irBlock
	phis           []irPhiDesc
	phiInputs      []irPhiInput
	extraArgs      []uint16
	tableTargets   []uint16
	constLUTs      []irConstLUT
	constLUTVals   []int32
	rpo            []uint16 // blocks in RPO order
	intervals      []irInterval
	callSites      []irCallSitePos
	nParams        int
	nLocals        int
	resultType     machineType // mtNone for void
	numSpillGP     int
	numSpillFP     int
	numGapSlots    int
	callSaveSlots  int
	callSiteOf     map[uint16]int
	usedCSGP       regMask
	usedCSFP       regMask
	altHomes       []irAltHome // arena-backed side-table indexed by ValueID (nil when no alt homes)
	promotedLo32GP regMask     // GP regs with active Tier-2 lo32 protection ranges
	lo32Ranges     *[32][]irPosRange
	hasAnyCall     bool
	hasAnyLoop     bool
	lazyCompile    bool
	opFlags        irOpFlags
	memMinBytes    uint64
	hasGCAlloc     bool
	hasAllocCall   bool
	hasV128        bool
	nonNullParams  uint64
	v128Consts     [][2]uint64
	memScans       []irMemScanDesc
	memVecAdds     []irMemVecAddDesc

	// Pooled scratch buffers reused across compilations (zero per-function heap allocs).
	raLiveIn       []uint64
	raLiveOut      []uint64
	raDef          []uint64
	raUse          []uint64
	raStart        []int32
	raEnd          []int32
	raWeight       []uint64
	raLastUse      []int32
	raPhiTgt       []uint16
	raPhiSrc       []uint16
	raRPOIdx       []int
	raIdom         []int
	raDomIn        []int32
	raDomOut       []int32
	raDomHead      []int32
	raDomNext      []int32
	raDomStack     []int32
	raDirtyBlk     []bool
	raNextDirty    []bool
	raHintReg      []Reg
	raUseCount     []uint16
	raDefEpoch     []uint16
	raDefPool      []uint16
	raCurDefs      []uint16
	raValStack     []uint16
	raCtrl         []irCtrlFrame
	raGVNUndo      []irGVNUndo
	raRPOVisited   []bool
	raRPOPost      []uint16
	raDCELive      []bool
	raDCEWork      []uint16
	raCSLiveVals   []uint16
	raCSLiveOff    []uint32
	raCSLiveEnd    []uint32
	raCurLive      []uint64
	raCSByNode     []int32
	raVisitedBlk   []bool
	raValToCross   []uint16
	raCrossToVal   []uint16
	raDefStart     []uint32
	raDefCross     []uint16
	raDefCursor    []uint32
	raValCrossCall []bool
	raValClobGP    []regMask
	raValClobFP    []regMask
	raGepFanout    []uint16
	raGepMaxEnd    []int32
	raGepWeight    []uint64
	raPhiCoalesced []bool
	raNoRemat      []bool
	raFinalEnd     []int32
	raSpillIdx     []int32
	fused          []bool

	// Additional pooled scratch for RPO, DCE, LICM, unrolling, and emitter.
	raAlwaysTrap     []bool
	raAlwaysExits    []bool
	raBlkHasCall     []bool
	raSinkTermSet    []bool
	raRPOStack       []irRPOFrame
	raColdSinkTerm   []uint16
	raColdSinkJump   []uint16
	raConstUses      []uint16
	raConstInLoop    []bool
	raInLoopEpoch    []uint32
	raUsedOuterEpoch []uint32
	raCandEpoch      []uint32
	raBlockedEpoch   []uint32
	raReachEpoch     []uint32
	emBranchPatches  []irBranchPatch
	emTablePatches   []irTablePatch
	emColdStubs      []irColdEdgeStub
	emJumpTables     []irJumpTable
	emGPMoves0       []irParMove
	emFPMoves0       []irParMove
	emGPMoves1       []irParMove
	emFPMoves1       []irParMove

	arena    *coreruntime.ScratchArena
	tmpArena *coreruntime.ScratchArena
	builder  *irBuilder
}

type irRPOFrame struct {
	blk uint16
	idx int
}

type irCallSitePos struct {
	nodeID    uint16
	loopDepth uint8
	pos       int32
	clobGP    regMask
	clobFP    regMask
	saveGP    regMask
	saveFP    regMask
}

var railIRScratchPool = sync.Pool{
	New: func() any {
		return &irFunc{
			blocks: make([]irBlock, 0, 64),
		}
	},
}

var railIRFastSlot struct {
	mu    sync.Mutex
	funcs []*irFunc
}

func clearIRArenaSlices(f *irFunc) {
	if cap(f.blocks) > 0 {
		allBlks := f.blocks[:cap(f.blocks)]
		for i := range allBlks {
			allBlks[i].preds = nil
			allBlks[i].nodes = nil
			allBlks[i].phis = nil
		}
	}
	f.nodes = nil
	f.phis = nil
	f.phiInputs = nil
	f.extraArgs = nil
	f.tableTargets = nil
	f.rpo = nil
	f.intervals = nil
	f.callSites = nil
	f.v128Consts = nil
	f.raLiveIn = nil
	f.raLiveOut = nil
	f.raDef = nil
	f.raUse = nil
	f.raStart = nil
	f.raEnd = nil
	f.raWeight = nil
	f.raLastUse = nil
	f.raPhiTgt = nil
	f.raPhiSrc = nil
	f.raRPOIdx = nil
	f.raIdom = nil
	f.raDomIn = nil
	f.raDomOut = nil
	f.raDomHead = nil
	f.raDomNext = nil
	f.raDomStack = nil
	f.raDirtyBlk = nil
	f.raNextDirty = nil
	f.raHintReg = nil
	f.raUseCount = nil
	f.raDefEpoch = nil
	f.raDefPool = nil
	f.raCurDefs = nil
	f.raValStack = nil
	f.raGVNUndo = nil
	f.raRPOVisited = nil
	f.raRPOPost = nil
	f.raDCELive = nil
	f.raDCEWork = nil
	f.raCSLiveVals = nil
	f.raCSLiveOff = nil
	f.raCSLiveEnd = nil
	f.raCurLive = nil
	f.raCSByNode = nil
	f.raVisitedBlk = nil
	f.raValToCross = nil
	f.raCrossToVal = nil
	f.raDefStart = nil
	f.raDefCross = nil
	f.raDefCursor = nil
	f.raValCrossCall = nil
	f.raValClobGP = nil
	f.raValClobFP = nil
	f.raGepFanout = nil
	f.raGepMaxEnd = nil
	f.raGepWeight = nil
	f.raPhiCoalesced = nil
	f.raNoRemat = nil
	f.raFinalEnd = nil
	f.raSpillIdx = nil
	f.fused = nil
	f.raAlwaysTrap = nil
	f.raAlwaysExits = nil
	f.raBlkHasCall = nil
	f.raSinkTermSet = nil
	f.raRPOStack = nil
	f.raColdSinkTerm = nil
	f.raColdSinkJump = nil
	f.raConstUses = nil
	f.raConstInLoop = nil
	f.raInLoopEpoch = nil
	f.raUsedOuterEpoch = nil
	f.raCandEpoch = nil
	f.raBlockedEpoch = nil
	f.raReachEpoch = nil
	f.emBranchPatches = nil
	f.emTablePatches = nil
	f.emColdStubs = nil
	f.emJumpTables = nil
	f.emGPMoves0 = nil
	f.emFPMoves0 = nil
	f.emGPMoves1 = nil
	f.emFPMoves1 = nil
	f.altHomes = nil
}

func resetIRFunc(f *irFunc) *irFunc {
	clearIRArenaSlices(f)
	if f.arena == nil || f.tmpArena == nil {
		if f.arena != nil || f.tmpArena != nil {
			releaseIRPair(f.arena, f.tmpArena)
		}
		f.arena, f.tmpArena = acquireIRPair()
	} else {
		f.arena.Reset()
		f.tmpArena.Reset()
	}
	f.blocks = f.blocks[:0]
	f.constLUTs = f.constLUTs[:0]
	f.constLUTVals = f.constLUTVals[:0]
	f.memScans = f.memScans[:0]
	f.memVecAdds = f.memVecAdds[:0]
	f.raCtrl = f.raCtrl[:0]
	f.nParams = 0
	f.nLocals = 0
	f.resultType = mtNone
	f.numSpillGP = 0
	f.numSpillFP = 0
	f.numGapSlots = 0
	f.callSaveSlots = 0
	f.callSiteOf = nil
	f.usedCSGP = 0
	f.usedCSFP = 0
	if f.promotedLo32GP != 0 {
		f.promotedLo32GP = 0
		if f.lo32Ranges != nil {
			for i := range f.lo32Ranges {
				f.lo32Ranges[i] = f.lo32Ranges[i][:0]
			}
		}
	}
	f.hasAnyCall = false
	f.hasAnyLoop = false
	f.lazyCompile = false
	f.opFlags = 0
	f.memMinBytes = 0
	f.hasGCAlloc = false
	f.hasAllocCall = false
	f.hasV128 = false
	f.nonNullParams = 0
	return f
}

func acquireIRFunc() *irFunc {
	railIRFastSlot.mu.Lock()
	var f *irFunc
	if n := len(railIRFastSlot.funcs); n > 0 {
		f = railIRFastSlot.funcs[n-1]
		railIRFastSlot.funcs[n-1] = nil
		railIRFastSlot.funcs = railIRFastSlot.funcs[:n-1]
	}
	railIRFastSlot.mu.Unlock()
	if f == nil {
		f = railIRScratchPool.Get().(*irFunc)
	}
	return resetIRFunc(f)
}

func releaseIRFunc(f *irFunc) {
	clearIRArenaSlices(f)
	if f.arena != nil || f.tmpArena != nil {
		releaseIRPair(f.arena, f.tmpArena)
		f.arena = nil
		f.tmpArena = nil
	}
	f.callSiteOf = nil
	if f.builder != nil {
		*f.builder = irBuilder{}
	}
	f.blocks = f.blocks[:0]
	f.constLUTs = f.constLUTs[:0]
	f.constLUTVals = f.constLUTVals[:0]
	f.memScans = f.memScans[:0]
	f.memVecAdds = f.memVecAdds[:0]
	if cap(f.raCtrl) > 256 {
		f.raCtrl = nil
	} else {
		allCtrl := f.raCtrl[:cap(f.raCtrl)]
		for i := range allCtrl {
			allCtrl[i].ifEntryDef = nil
			if cap(allCtrl[i].incoming) > 0 {
				clear(allCtrl[i].incoming[:cap(allCtrl[i].incoming)])
				allCtrl[i].incoming = allCtrl[i].incoming[:0]
			}
		}
		f.raCtrl = f.raCtrl[:0]
	}
	if cap(f.blocks) > 1024 {
		f.blocks = nil
	}
	maxKeep := irArenaPoolMax()
	railIRFastSlot.mu.Lock()
	if len(railIRFastSlot.funcs) < maxKeep {
		railIRFastSlot.funcs = append(railIRFastSlot.funcs, f)
		railIRFastSlot.mu.Unlock()
		return
	}
	railIRFastSlot.mu.Unlock()
	railIRScratchPool.Put(f)
}
