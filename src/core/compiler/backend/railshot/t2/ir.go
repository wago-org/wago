// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"errors"
	"math/bits"
	"sync"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/codegen"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// ErrFallback signals that a function is ineligible for Tier 2/3 SSA
// compilation and must be compiled by Tier 1 (Valent Blocks).
var ErrFallback = errors.New("railshot/t2: fallback to tier 1")

const (
	MaxNodes  = 60000
	MaxBlocks = 8192
	MaxLocals = 1024
	NoVal     = uint16(0xFFFF)
	NoBlock   = uint16(0xFFFF)
	NoSlot    = int16(-1)
)

// Reg is a target-independent physical register index (0..31); RegNone marks
// unallocated / spilled / rematerialized values.
type Reg uint8

const RegNone Reg = 0xFF

// RegMask is a 32-bit physical register bitset supporting amd64 (16 regs),
// arm64 (32 regs), and riscv64 (32 regs).
type RegMask uint32

func (m RegMask) Has(r Reg) bool { return r < 32 && (m&(1<<r)) != 0 }
func (m RegMask) Add(r Reg) RegMask {
	if r < 32 {
		return m | (1 << r)
	}
	return m
}
func (m RegMask) Remove(r Reg) RegMask {
	if r < 32 {
		return m &^ (1 << r)
	}
	return m
}
func (m RegMask) Union(o RegMask) RegMask { return m | o }
func (m RegMask) Count() int              { return bits.OnesCount32(uint32(m)) }
func (m RegMask) First() Reg {
	if m == 0 {
		return RegNone
	}
	return Reg(bits.TrailingZeros32(uint32(m)))
}

func (m RegMask) Intersects(o RegMask) bool { return (m & o) != 0 }

// IsIntValType reports whether vt is an integer scalar Wasm type.
func IsIntValType(vt wasm.ValType) bool { return vt == wasm.I32 || vt == wasm.I64 }

// IsFloatValType reports whether vt is a float scalar Wasm type.
func IsFloatValType(vt wasm.ValType) bool { return vt == wasm.F32 || vt == wasm.F64 }

// BitMarked checks bit membership in a packed []uint64 bitset.
func BitMarked(wordBits []uint64, bit int) bool {
	if bit < 0 {
		return false
	}
	w := bit >> 6
	if w >= len(wordBits) {
		return false
	}
	return (wordBits[w] & (1 << uint(bit&63))) != 0
}

// MachineType identifies the register bank and width of an SSA value.
type MachineType uint8

const (
	MtNone MachineType = iota
	MtI32
	MtI64
	MtF32
	MtF64
	MtV128
)

func (t MachineType) IsFloat() bool  { return t == MtF32 || t == MtF64 }
func (t MachineType) IsFPBank() bool { return t == MtF32 || t == MtF64 || t == MtV128 }
func (t MachineType) IsInt() bool    { return t == MtI32 || t == MtI64 }

// MachineTypeOf converts a Wasm ValType to a MachineType.
func MachineTypeOf(vt wasm.ValType) MachineType {
	switch vt {
	case wasm.I32:
		return MtI32
	case wasm.I64:
		return MtI64
	case wasm.F32:
		return MtF32
	case wasm.F64:
		return MtF64
	case wasm.V128:
		return MtV128
	default:
		// Reference types are 64-bit integer handles/pointers.
		return MtI64
	}
}

// Op identifies a unified Tier 2/3 SSA operation shared across amd64, arm64,
// and riscv64.
type Op uint8

const (
	OpNop           Op = iota
	OpParam            // Imm32 = param index
	OpPhi              // Arg0 = phi index in Func.Phis
	OpCopy             // Arg0 = source ValueID (live-range split)
	OpHostBase         // Arg0 = i32 guest addr -> memBase + uint64(uint32(addr)) (MtI64)
	OpHostConstBase    // Imm32 = guest const offset -> memBase + uint64(Imm32) (MtI64)
	OpSpillGap         // Arg0 = source ValueID -> store to dedicated gap slot Imm32
	OpReloadGap        // Imm32 = dedicated gap slot -> load into PhysReg/HomeSlot
	OpConstI32         // Imm64 = int32 value
	OpConstI64         // Imm64 = int64 value
	OpConstF32         // Imm64 = float32 bits
	OpConstF64         // Imm64 = float64 bits

	// Integer unary
	OpI32Eqz
	OpI64Eqz
	OpI32Clz
	OpI32Ctz
	OpI32Popcnt
	OpI32Bswap
	OpI64Clz
	OpI64Ctz
	OpI64Popcnt
	OpPrefixXor // inclusive prefix-XOR (PMULL on arm64 when available)

	// Integer binary
	OpI32Add
	OpI32Sub
	OpI32Mul
	OpI32Umulh // (uint64(uint32(Arg0)) * uint64(uint32(Arg1))) >> (32 + Sub)
	OpI32Smulh // int32((int64(int32(Arg0)) * int64(int32(Arg1))) >> (32 + Sub))
	OpI32DivS
	OpI32DivU
	OpI32RemS
	OpI32RemU
	OpI32MulDivCheck // i32.eq/ne(i32.div_s(i32.mul(Arg0, Arg1), Arg0), Arg1)
	OpI32And
	OpI32Or
	OpI32Xor
	OpI32Shl
	OpI32ShrS
	OpI32ShrU
	OpI32Rotl
	OpI32Rotr

	OpI64Add
	OpI64Sub
	OpI64Mul
	OpI64Umulh
	OpI64Smulh
	OpI64DivS
	OpI64DivU
	OpI64RemS
	OpI64RemU
	OpI64MulDivCheck
	OpI64And
	OpI64Or
	OpI64Xor
	OpI64Shl
	OpI64ShrS
	OpI64ShrU
	OpI64Rotl
	OpI64Rotr

	// Integer compares (result MtI32)
	OpI32Eq
	OpI32Ne
	OpI32LtS
	OpI32LtU
	OpI32GtS
	OpI32GtU
	OpI32LeS
	OpI32LeU
	OpI32GeS
	OpI32GeU

	OpI64Eq
	OpI64Ne
	OpI64LtS
	OpI64LtU
	OpI64GtS
	OpI64GtU
	OpI64LeS
	OpI64LeU
	OpI64GeS
	OpI64GeU

	// Float unary
	OpF32Abs
	OpF32Neg
	OpF32Ceil
	OpF32Floor
	OpF32Trunc
	OpF32Nearest
	OpF32Sqrt

	OpF64Abs
	OpF64Neg
	OpF64Ceil
	OpF64Floor
	OpF64Trunc
	OpF64Nearest
	OpF64Sqrt

	// Float binary
	OpF32Add
	OpF32Sub
	OpF32Mul
	OpF32Div
	OpF32Min
	OpF32Max
	OpF32Copysign

	OpF64Add
	OpF64Sub
	OpF64Mul
	OpF64Div
	OpF64Min
	OpF64Max
	OpF64Copysign

	// Float compares (result MtI32)
	OpF32Eq
	OpF32Ne
	OpF32Lt
	OpF32Gt
	OpF32Le
	OpF32Ge

	OpF64Eq
	OpF64Ne
	OpF64Lt
	OpF64Gt
	OpF64Le
	OpF64Ge

	// Conversions
	OpI32WrapI64
	OpI64ExtendI32S
	OpI64ExtendI32U
	OpI32Extend8S
	OpI32Extend16S
	OpI64Extend8S
	OpI64Extend16S
	OpI64Extend32S
	OpI32TruncF32S
	OpI32TruncF32U
	OpI32TruncF64S
	OpI32TruncF64U
	OpI64TruncF32S
	OpI64TruncF32U
	OpI64TruncF64S
	OpI64TruncF64U
	OpI32TruncSatF32S
	OpI32TruncSatF32U
	OpI32TruncSatF64S
	OpI32TruncSatF64U
	OpI64TruncSatF32S
	OpI64TruncSatF32U
	OpI64TruncSatF64S
	OpI64TruncSatF64U
	OpF32ConvertI32S
	OpF32ConvertI32U
	OpF32ConvertI64S
	OpF32ConvertI64U
	OpF32DemoteF64
	OpF64ConvertI32S
	OpF64ConvertI32U
	OpF64ConvertI64S
	OpF64ConvertI64U
	OpF64PromoteF32
	OpI32ReinterpretF32
	OpI64ReinterpretF64
	OpF32ReinterpretI32
	OpF64ReinterpretI64

	// Select: Arg0=trueVal, Arg1=falseVal, Arg2=cond
	OpSelect

	// Globals & memory
	OpGlobalGet // Imm32 = globalIdx
	OpGlobalSet // Arg0 = val, Imm32 = globalIdx
	OpMemSize   // result MtI32
	OpMemGrow   // Arg0 = delta (MtI32), result MtI32
	OpLoad      // Arg0 = addr, Imm32 = offset, Sub = MemKind | MemFlags
	OpStore     // Arg0 = addr, Arg1 = val, Imm32 = offset, Sub = MemKind | MemFlags
	OpMemCopy   // Arg0 = dst, Arg1 = src, Arg2 = count (memory 0)
	OpMemFill   // Arg0 = dst, Arg1 = val, Arg2 = count (memory 0)

	// Calls
	OpCall         // Imm32 = localCalleeIdx, Arg0 = argStart in ExtraArgs, Arg1 = argCount
	OpCallIndirect // Imm32 = typeIdx, Arg0 = argStart in ExtraArgs, Arg1 = argCount+1

	// Trap
	OpUnreachable

	// v6 WasmGC ops
	OpGCV6Decode      // Arg0 = ref (MtI64) -> CAGE_BASE + (ref << 2)
	OpGCV6AsNonNull   // Arg0 = ref (MtI64) -> traps null if 0, returns ref
	OpGCV6ArrayLen    // Arg0 = decodedAddr (MtI64) -> load len (MtI32)
	OpGCV6BoundsCheck // Arg0 = idx (MtI32), Arg1 = len (MtI32) -> trap if idx >=u len
	OpGCV6StructGet   // Arg0 = decodedAddr (MtI64), Imm32 = byteOff, Sub = MemKind
	OpGCV6StructSet   // Arg0 = addr (MtI64), Arg1 = val, Imm32 = byteOff, Sub = MemKind | MemRefBarrierFlag
	OpGCV6ArrayLoad   // Arg0 = payloadAddr (MtI64), Arg1 = idx (MtI32), Sub = MemKind
	OpGCV6ElemAddr    // Arg0 = payloadAddr (MtI64), Arg1 = idx (MtI32), Sub = shift
	OpGCV6RefTest     // Arg0 = ref (MtI64), Imm32 = typeIdx, Sub = flags -> MtI32
	OpGCV6RefCast     // Arg0 = ref (MtI64), Imm32 = typeIdx, Sub = flags -> MtI64
	OpGCV6TypeHeader  // Imm32 = typeIdx -> MtI32 expected HeaderWord
	OpGCV6StructAlloc // Imm32 = typeIdx, Sub = flags -> MtI64 WasmRef
	OpGCV6ArrayAlloc  // Arg0 = len (MtI32), Imm32 = typeIdx, Imm64 = elemSize, Sub = flags -> MtI64 WasmRef
	OpGCV6RefFunc     // Imm32 = funcIdx -> MtI64 TableEntry*

	// Wasm v128 SIMD ops
	OpConstV128   // Imm32 = index into Func.V128Consts ([2]uint64), Typ = MtV128
	OpV128Unary   // Arg0, Imm32 = Wasm 0xfd sub-opcode, Sub = lane
	OpV128Binary  // Arg0, Arg1, Imm32 = Wasm 0xfd sub-opcode, Sub = lane/flags
	OpV128Ternary // Arg0, Arg1, Arg2, Imm32 = Wasm 0xfd sub-opcode
)

// Load/store sub-kinds encoded in Node.Sub (low 5 bits) and modifier flags.
const (
	MemI32             uint8 = 0  // 4B
	MemI64             uint8 = 1  // 8B
	MemF32             uint8 = 2  // 4B float
	MemF64             uint8 = 3  // 8B float
	MemI8S             uint8 = 4  // 1B signed
	MemI8U             uint8 = 5  // 1B unsigned
	MemI16S            uint8 = 6  // 2B signed
	MemI16U            uint8 = 7  // 2B unsigned
	MemI32S            uint8 = 8  // 4B signed -> i64
	MemI32U            uint8 = 9  // 4B unsigned -> i64
	MemV128            uint8 = 10 // 16B v128.load / v128.store
	MemV128Load8x8S    uint8 = 11
	MemV128Load8x8U    uint8 = 12
	MemV128Load16x4S   uint8 = 13
	MemV128Load16x4U   uint8 = 14
	MemV128Load32x2S   uint8 = 15
	MemV128Load32x2U   uint8 = 16
	MemV128Load8Splat  uint8 = 17
	MemV128Load16Splat uint8 = 18
	MemV128Load32Splat uint8 = 19
	MemV128Load64Splat uint8 = 20
	MemV128Load32Zero  uint8 = 21
	MemV128Load64Zero  uint8 = 22

	MemHostBaseFlag   uint8 = 0x80 // Arg0 is OpHostBase, Imm32 is disp
	MemConstBaseFlag  uint8 = 0x40 // Arg2 is OpHostConstBase, Arg0 is i32 index
	MemScaledIdxFlag  uint8 = 0x20 // Arg0 is unshifted index (UXTW #s / SIB scale)
	MemRefBarrierFlag uint8 = 0x20 // OpGCV6StructSet stores a traced WasmRef
	MemFlagMask       uint8 = 0xE0

	// Node.Flags bits (non-overlapping with Sub so SIB scale never collides with MemKind).
	FlagAluNeedOF  uint8 = 0x01 // Add/Sub must set overflow flag
	FlagScaleShift uint8 = 1    // 2-bit SIB scale in Node.Flags (0=*1, 1=*2, 2=*4, 3=*8)
	FlagScaleMask  uint8 = 0x06
	FlagDivSafe    uint8 = 0x08 // Div/Rem proven non-trapping
)

// MemSubWidth returns the byte access width of a memory Sub kind.
func MemSubWidth(sub uint8) uint8 {
	switch sub &^ MemFlagMask {
	case MemI8S, MemI8U, MemV128Load8Splat:
		return 1
	case MemI16S, MemI16U, MemV128Load16Splat:
		return 2
	case MemI64, MemF64,
		MemV128Load8x8S, MemV128Load8x8U,
		MemV128Load16x4S, MemV128Load16x4U,
		MemV128Load32x2S, MemV128Load32x2U,
		MemV128Load64Splat, MemV128Load64Zero:
		return 8
	case MemV128:
		return 16
	default:
		return 4
	}
}

// MemSizeBytes returns the byte size of an unflagged MemKind.
func MemSizeBytes(sub uint8) int {
	return int(MemSubWidth(sub))
}

// MemSignedWide classifies integer load sign-extension and 64-bit width.
func MemSignedWide(sub uint8) (signed, wide bool) {
	switch sub &^ MemFlagMask {
	case MemI8S, MemI16S:
		return true, false
	case MemI32S:
		return true, true
	case MemI64:
		return false, true
	default:
		return false, false
	}
}

// InvertIntCmpOp returns the logically negated integer compare Op (or OpNop).
func InvertIntCmpOp(op Op) Op {
	switch op {
	case OpI32Eq:
		return OpI32Ne
	case OpI32Ne:
		return OpI32Eq
	case OpI32LtS:
		return OpI32GeS
	case OpI32GeS:
		return OpI32LtS
	case OpI32GtS:
		return OpI32LeS
	case OpI32LeS:
		return OpI32GtS
	case OpI32LtU:
		return OpI32GeU
	case OpI32GeU:
		return OpI32LtU
	case OpI32GtU:
		return OpI32LeU
	case OpI32LeU:
		return OpI32GtU
	case OpI64Eq:
		return OpI64Ne
	case OpI64Ne:
		return OpI64Eq
	case OpI64LtS:
		return OpI64GeS
	case OpI64GeS:
		return OpI64LtS
	case OpI64GtS:
		return OpI64LeS
	case OpI64LeS:
		return OpI64GtS
	case OpI64LtU:
		return OpI64GeU
	case OpI64GeU:
		return OpI64LtU
	case OpI64GtU:
		return OpI64LeU
	case OpI64LeU:
		return OpI64GtU
	default:
		return OpNop
	}
}

// SwapIntCmpOp returns the operand-swapped integer compare Op (or OpNop).
func SwapIntCmpOp(op Op) Op {
	switch op {
	case OpI32Eq, OpI32Ne, OpI64Eq, OpI64Ne:
		return op
	case OpI32LtS:
		return OpI32GtS
	case OpI32GtS:
		return OpI32LtS
	case OpI32LeS:
		return OpI32GeS
	case OpI32GeS:
		return OpI32LeS
	case OpI32LtU:
		return OpI32GtU
	case OpI32GtU:
		return OpI32LtU
	case OpI32LeU:
		return OpI32GeU
	case OpI32GeU:
		return OpI32LeU
	case OpI64LtS:
		return OpI64GtS
	case OpI64GtS:
		return OpI64LtS
	case OpI64LeS:
		return OpI64GeS
	case OpI64GeS:
		return OpI64LeS
	case OpI64LtU:
		return OpI64GtU
	case OpI64GtU:
		return OpI64LtU
	case OpI64LeU:
		return OpI64GeU
	case OpI64GeU:
		return OpI64LeU
	default:
		return OpNop
	}
}

// SigFitsRegABI reports whether ft fits the target's direct register ABI
// for single-or-zero result Tier 2/3 functions and calls.
func SigFitsRegABI(target *Target, ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 {
		return false
	}
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case IsIntValType(t):
			gp++
		case IsFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(target.Regs.IntArgRegs) || fp > len(target.Regs.FPArgRegs) {
		return false
	}
	for _, t := range ft.Results {
		if !IsIntValType(t) && !IsFloatValType(t) {
			return false
		}
	}
	return true
}

// SigFitsV6RefRegABI reports whether ft contains a WasmRef and fits the v6 GC
// register ABI on target (all WasmRefs passed in GP arg registers).
func SigFitsV6RefRegABI(target *Target, ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 {
		return false
	}
	hasRef := false
	gp, fp := 0, 0
	for _, t := range ft.Params {
		switch {
		case IsIntValType(t):
			gp++
		case t.Kind() == wasm.ValRef:
			gp++
			hasRef = true
		case IsFloatValType(t):
			fp++
		default:
			return false
		}
	}
	if gp > len(target.Regs.IntArgRegs) || fp > len(target.Regs.FPArgRegs) {
		return false
	}
	if len(ft.Results) == 1 {
		r := ft.Results[0]
		if r.Kind() == wasm.ValRef {
			hasRef = true
		} else if !IsIntValType(r) && !IsFloatValType(r) {
			return false
		}
	}
	return hasRef
}

// SigFitsWrapperABI reports whether ft can be invoked via the scalar wrapper ABI.
func SigFitsWrapperABI(ft *wasm.CompType) bool {
	if ft == nil || len(ft.Results) > 1 || len(ft.Params) > 256 {
		return false
	}
	for _, pt := range ft.Params {
		if !IsIntValType(pt) && !IsFloatValType(pt) {
			return false
		}
	}
	for _, rt := range ft.Results {
		if !IsIntValType(rt) && !IsFloatValType(rt) {
			return false
		}
	}
	return true
}

func (op Op) IsPure() bool {
	switch op {
	case OpGlobalSet, OpStore, OpMemCopy, OpMemFill, OpCall, OpCallIndirect, OpUnreachable,
		OpSpillGap, OpReloadGap,
		OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU, OpI32MulDivCheck,
		OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU, OpI64MulDivCheck,
		OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
		OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
		OpLoad, OpGlobalGet, OpMemSize, OpMemGrow,
		OpGCV6AsNonNull, OpGCV6ArrayLen, OpGCV6BoundsCheck, OpGCV6StructGet, OpGCV6StructSet, OpGCV6ArrayLoad, OpGCV6RefCast, OpGCV6StructAlloc, OpGCV6ArrayAlloc:
		return false
	default:
		return true
	}
}

func (op Op) IsConst() bool {
	return op >= OpConstI32 && op <= OpConstF64
}

func (op Op) IsCompare() bool {
	return (op >= OpI32Eq && op <= OpI64GeU) || (op >= OpF32Eq && op <= OpF64Ge) || op == OpI32Eqz || op == OpI64Eqz
}

func (op Op) IsFloatCompare() bool {
	return op >= OpF32Eq && op <= OpF64Ge
}

func (op Op) IsOrderedFloatCompare() bool {
	return op == OpF32Gt || op == OpF32Ge || op == OpF32Lt || op == OpF32Le ||
		op == OpF64Gt || op == OpF64Ge || op == OpF64Lt || op == OpF64Le
}

func (op Op) HasResult() bool {
	switch op {
	case OpNop, OpGlobalSet, OpStore, OpMemCopy, OpMemFill, OpUnreachable, OpSpillGap, OpGCV6StructSet, OpGCV6BoundsCheck:
		return false
	default:
		return true
	}
}

// IsV128CondOp reports whether nd is a v128 boolean predicate (any_true/all_true).
func IsV128CondOp(nd *Node) bool {
	if nd.Op != OpV128Unary {
		return false
	}
	switch nd.Imm32 {
	case 83, 99, 131, 163, 195:
		return true
	}
	return false
}

// Node is a compact 32-byte SSA IR node stored contiguously in Func.Nodes.
type Node struct {
	Op       Op
	Typ      MachineType
	Sub      uint8  // mem kind / sub-flags
	Flags    uint8  // FlagAluNeedOF / SIB scale / FlagDivSafe
	Dead     bool   // marked dead by DCE
	Remat    bool   // rematerialized at uses (no reg/slot)
	IsGCRef  bool   // traced WasmGC reference (exact stackmaps)
	RefKind  uint8  // 0=unknown, 1=nullable concrete ref, 2=non-null concrete ref
	Arg0     uint16 // ValueID or ExtraArgs start or PhiIdx
	Arg1     uint16 // ValueID or ExtraArgs count
	Arg2     uint16 // ValueID (Select / MemCopy / MemFill / ConstBase)
	Block    uint16 // owning block ID
	Imm32    uint32 // offset / globalIdx / calleeIdx / paramIdx
	Imm64    uint64 // constant bits
	PhysReg  Reg    // allocated physical register (or RegNone)
	HomeSlot int16  // packed spill slot index (>= 0) or NoSlot
	Pos      int32  // linear program position assigned for regalloc
}

func (n *Node) MemKind() uint8  { return n.Sub &^ MemFlagMask }
func (n *Node) MemFlags() uint8 { return n.Sub & MemFlagMask }
func (n *Node) MemScale() uint8 { return (n.Flags & FlagScaleMask) >> FlagScaleShift }
func (n *Node) SetMemScale(shift uint8) {
	n.Flags = (n.Flags &^ FlagScaleMask) | ((shift << FlagScaleShift) & FlagScaleMask)
	if shift != 0 {
		n.Sub |= MemScaledIdxFlag
	} else {
		n.Sub &^= MemScaledIdxFlag
	}
}
func (n *Node) NeedOF() bool  { return (n.Flags & FlagAluNeedOF) != 0 }
func (n *Node) SetNeedOF()    { n.Flags |= FlagAluNeedOF }
func (n *Node) DivSafe() bool { return (n.Flags & FlagDivSafe) != 0 }
func (n *Node) SetDivSafe()   { n.Flags |= FlagDivSafe }

// ImmutableTableHint carries module-owned table immutability facts into t2.Build.
type ImmutableTableHint struct {
	Local             bool
	PreparedLocal     bool
	InternalEntries   bool
	PreparedTargets   []uint64
	TypeKey           uint64
	Typed             bool
	MonomorphicTarget int
}

// ModuleGlobalPin associates a Wasm global index with a dedicated pinned GP register.
type ModuleGlobalPin struct {
	Global uint32
	Reg    Reg
}

// BuildConfig configures Wasm-to-SSA lowering in t2.Build.
type BuildConfig struct {
	Target               *Target
	Module               *wasm.Module
	FuncIdx              int
	FuncType             *wasm.CompType
	LocalTypes           []MachineType
	Body                 []byte
	AllowInline          bool
	RegABIEnabled        bool
	InHotCaller          bool
	CalleeClobbers       []CalleeClobber
	GlobalInitOnlyWriter []int32
	StartGlobalConsts    []shared.StartGlobalConst
	StartReachable       []bool
	StartFuncIdx         int
	ImmutableTable       ImmutableTableHint
	GCTypeLayouts        []codegen.GCTypeLayout
	V6GCMode             bool
	V6AllocMode          bool
	V6NoRefRegABI        bool
	LazyCompile          bool
	Reuse                *Func
}

// TermKind classifies a basic block terminator.
type TermKind uint8

const (
	TermNone    TermKind = iota
	TermJump             // unconditional jump to Succ0
	TermBranch           // if TermCond != 0 -> Succ0 else Succ1
	TermBrTable          // switch TermCond -> TableTargets[TableStart:TableStart+TableCount], default = Succ0
	TermReturn           // return TermCond (or NoVal if void)
	TermTrap             // unreachable
)

type PhiDesc struct {
	ValID   uint16
	Local   uint16 // Wasm local index or 0xFFFF for stack merge
	Typ     MachineType
	Block   uint16
	InStart uint32 // start in Func.PhiInputs
	InCount uint16
	InCap   uint16
}

type PhiInput struct {
	Pred uint16
	Val  uint16
}

type Block struct {
	ID            uint16
	LoopDepth     uint8
	IsLoopHdr     bool
	TermOvf       bool   // TermBranch tests overflow flag set by TermCond
	HasVecPlan    bool   // true when VecPlan is attached and valid for this loop header
	LoopEndBlk    uint16 // inclusive last block in loop body (for loop headers)
	Idom          uint16
	Preds         []uint16
	Nodes         []uint16
	Phis          []uint16
	Term          TermKind
	TermCond      uint16
	Succ0         uint16
	Succ1         uint16
	TableStart    uint32
	TableCount    uint32
	StartPos      int32
	EndPos        int32
	CodeOff       int
	LoopScalarOff int
	LoopLiveGP    RegMask
	LoopLiveFP    RegMask
	LoopEntryFP   RegMask
}

type Interval struct {
	Val       uint16
	Start     int32
	End       int32
	Weight    uint64
	IsFloat   bool
	IsConst   bool
	CrossCall bool
	ClobGP    RegMask
	ClobFP    RegMask
	HintReg   Reg
}

type CallSitePos struct {
	NodeID    uint16
	LoopDepth uint8
	Pos       int32
	ClobGP    RegMask
	ClobFP    RegMask
	SaveGP    RegMask
	SaveFP    RegMask
}

type CalleeClobber struct {
	GP               RegMask
	FP               RegMask
	WrittenGlobals   uint64
	Valid            bool
	GlobalsValid     bool
	WritesHighGlobal bool
}

type AltHomeKind uint8

const (
	AltNone     AltHomeKind = iota
	AltHi32                 // packed into bits 32..63 of GP reg
	AltFPScalar             // scalar FP reg
	AltFPLane32             // 32-bit vector lane
	AltFPLane64             // 64-bit vector lane
)

type AltHome struct {
	Kind AltHomeKind
	Reg  Reg
	Lane uint8
}

type PosRange struct {
	Start int32
	End   int32
}

type OpFlags uint16

const (
	FlagMem OpFlags = 1 << iota
	FlagDivRem
	FlagSelect
	FlagGlobal
	FlagFloat
	FlagI64Mul
	FlagIntMul
	FlagShift
	FlagBitwise
	FlagBrTable
)

// OpFlagTable and CSEOpKind classify every Op in O(1).
var OpFlagTable [256]OpFlags
var CSEOpKind [256]uint8 // 0=not CSE, 1=non-commutative, 2=commutative

func init() {
	for _, op := range []Op{OpLoad, OpStore, OpMemCopy, OpMemFill} {
		OpFlagTable[op] |= FlagMem
	}
	for _, op := range []Op{OpI32DivS, OpI32DivU, OpI32RemS, OpI32RemU, OpI64DivS, OpI64DivU, OpI64RemS, OpI64RemU} {
		OpFlagTable[op] |= FlagDivRem
	}
	OpFlagTable[OpSelect] |= FlagSelect
	for _, op := range []Op{OpGlobalGet, OpGlobalSet} {
		OpFlagTable[op] |= FlagGlobal
	}
	for op := OpF32Abs; op <= OpF64ReinterpretI64; op++ {
		OpFlagTable[op] |= FlagFloat
	}
	OpFlagTable[OpConstF32] |= FlagFloat
	OpFlagTable[OpConstF64] |= FlagFloat
	OpFlagTable[OpI64Mul] |= FlagI64Mul | FlagIntMul
	OpFlagTable[OpI32Mul] |= FlagIntMul
	for _, op := range []Op{OpI32Shl, OpI32ShrS, OpI32ShrU, OpI32Rotl, OpI32Rotr, OpI64Shl, OpI64ShrS, OpI64ShrU, OpI64Rotl, OpI64Rotr} {
		OpFlagTable[op] |= FlagShift
	}
	for _, op := range []Op{OpI32And, OpI32Or, OpI32Xor, OpI64And, OpI64Or, OpI64Xor} {
		OpFlagTable[op] |= FlagBitwise
	}
	for _, op := range []Op{
		OpI32Add, OpI32And, OpI32Or, OpI32Xor,
		OpI64Add, OpI64And, OpI64Or, OpI64Xor,
		OpF32Add, OpF32Mul, OpF64Add, OpF64Mul,
	} {
		CSEOpKind[op] = 2
	}
	for _, op := range []Op{
		OpI32Sub, OpI32Rotl, OpI32Rotr,
		OpI64Sub, OpI64Rotl, OpI64Rotr,
		OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
		OpI32Umulh, OpI32Smulh, OpI64Umulh, OpI64Smulh,
		OpI64Clz, OpI64Ctz, OpI64Popcnt,
		OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
		OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
		OpF32Sub, OpF32Div, OpF64Sub, OpF64Div,
		OpF32Abs, OpF32Neg, OpF32Sqrt, OpF64Abs, OpF64Neg, OpF64Sqrt,
		OpHostBase, OpHostConstBase, OpSelect,
	} {
		CSEOpKind[op] = 1
	}
}

// target returns the active Target descriptor (defaulting to TargetARM64 if nil).
func (f *Func) target() *Target {
	if f.Target != nil {
		return f.Target
	}
	return &TargetARM64
}

// RemapNodeArgs replaces every ValueID operand of non-const, non-phi node nd via fn.
func (f *Func) RemapNodeArgs(nd *Node, fn func(uint16) uint16) {
	switch nd.Op {
	case OpCall, OpCallIndirect:
		for k := uint16(0); k < nd.Arg1; k++ {
			f.ExtraArgs[nd.Arg0+k] = fn(f.ExtraArgs[nd.Arg0+k])
		}
	case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
		nd.Arg0 = fn(nd.Arg0)
		nd.Arg1 = fn(nd.Arg1)
		nd.Arg2 = fn(nd.Arg2)
	case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi, OpGCV6RefFunc, OpGCV6TypeHeader:
	case OpLoad:
		nd.Arg0 = fn(nd.Arg0)
		if nd.Sub&MemConstBaseFlag != 0 {
			nd.Arg2 = fn(nd.Arg2)
		}
	case OpStore:
		nd.Arg0 = fn(nd.Arg0)
		nd.Arg1 = fn(nd.Arg1)
		if nd.Sub&MemConstBaseFlag != 0 {
			nd.Arg2 = fn(nd.Arg2)
		}
	case OpCopy, OpHostBase, OpGlobalSet, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
		OpI64Clz, OpI64Ctz, OpI64Popcnt, OpPrefixXor,
		OpF32Abs, OpF32Neg, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest, OpF32Sqrt,
		OpF64Abs, OpF64Neg, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest, OpF64Sqrt,
		OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
		OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
		OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
		OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
		OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
		OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
		OpF32ConvertI32S, OpF32ConvertI32U, OpF32ConvertI64S, OpF32ConvertI64U,
		OpF32DemoteF64, OpF64ConvertI32S, OpF64ConvertI32U, OpF64ConvertI64S, OpF64ConvertI64U,
		OpF64PromoteF32, OpI32ReinterpretF32, OpI64ReinterpretF64, OpF32ReinterpretI32, OpF64ReinterpretI64, OpV128Unary,
		OpGCV6Decode, OpGCV6AsNonNull, OpGCV6ArrayLen, OpGCV6StructGet, OpGCV6RefTest, OpGCV6RefCast, OpGCV6ArrayAlloc:
		nd.Arg0 = fn(nd.Arg0)
	case OpGCV6StructAlloc:
		if nd.Arg0 != NoVal {
			nd.Arg0 = fn(nd.Arg0)
		}
		if nd.Arg1 != NoVal {
			nd.Arg1 = fn(nd.Arg1)
		}
	default:
		nd.Arg0 = fn(nd.Arg0)
		if nd.Arg1 != NoVal {
			nd.Arg1 = fn(nd.Arg1)
		}
	}
}

// VisitNodeArgs invokes fn on a pointer to every ValueID operand of non-const, non-phi node nd.
func (f *Func) VisitNodeArgs(nd *Node, fn func(*uint16)) {
	switch nd.Op {
	case OpCall, OpCallIndirect:
		for k := uint16(0); k < nd.Arg1; k++ {
			fn(&f.ExtraArgs[nd.Arg0+k])
		}
	case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
		fn(&nd.Arg0)
		fn(&nd.Arg1)
		fn(&nd.Arg2)
	case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi, OpGCV6RefFunc, OpGCV6TypeHeader:
	case OpLoad:
		fn(&nd.Arg0)
		if nd.Sub&MemConstBaseFlag != 0 {
			fn(&nd.Arg2)
		}
	case OpStore:
		fn(&nd.Arg0)
		fn(&nd.Arg1)
		if nd.Sub&MemConstBaseFlag != 0 {
			fn(&nd.Arg2)
		}
	case OpCopy, OpHostBase, OpGlobalSet, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
		OpI64Clz, OpI64Ctz, OpI64Popcnt, OpPrefixXor,
		OpF32Abs, OpF32Neg, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest, OpF32Sqrt,
		OpF64Abs, OpF64Neg, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest, OpF64Sqrt,
		OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
		OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
		OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
		OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
		OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
		OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
		OpF32ConvertI32S, OpF32ConvertI32U, OpF32ConvertI64S, OpF32ConvertI64U,
		OpF32DemoteF64, OpF64ConvertI32S, OpF64ConvertI32U, OpF64ConvertI64S, OpF64ConvertI64U,
		OpF64PromoteF32, OpI32ReinterpretF32, OpI64ReinterpretF64, OpF32ReinterpretI32, OpF64ReinterpretI64, OpV128Unary,
		OpGCV6Decode, OpGCV6AsNonNull, OpGCV6ArrayLen, OpGCV6StructGet, OpGCV6RefTest, OpGCV6RefCast, OpGCV6ArrayAlloc:
		fn(&nd.Arg0)
	case OpGCV6StructAlloc:
		if nd.Arg0 != NoVal {
			fn(&nd.Arg0)
		}
		if nd.Arg1 != NoVal {
			fn(&nd.Arg1)
		}
	default:
		fn(&nd.Arg0)
		if nd.Arg1 != NoVal {
			fn(&nd.Arg1)
		}
	}
}

// NodeArgs returns the ValueID operands of non-const, non-phi node nd without
// allocating closures or escaping buffers.
func (f *Func) NodeArgs(nd *Node) (args [3]uint16, n int, extra []uint16) {
	switch nd.Op {
	case OpCall, OpCallIndirect:
		return args, 0, f.ExtraArgs[nd.Arg0 : nd.Arg0+nd.Arg1]
	case OpSelect, OpMemCopy, OpMemFill, OpV128Ternary:
		args[0] = nd.Arg0
		args[1] = nd.Arg1
		args[2] = nd.Arg2
		return args, 3, nil
	case OpParam, OpConstI32, OpConstI64, OpConstF32, OpConstF64, OpGlobalGet, OpMemSize, OpHostConstBase, OpConstV128, OpReloadGap, OpUnreachable, OpNop, OpPhi, OpGCV6RefFunc, OpGCV6TypeHeader:
		return args, 0, nil
	case OpLoad:
		args[0] = nd.Arg0
		if nd.Sub&MemConstBaseFlag != 0 {
			args[1] = nd.Arg2
			return args, 2, nil
		}
		return args, 1, nil
	case OpStore:
		args[0] = nd.Arg0
		args[1] = nd.Arg1
		if nd.Sub&MemConstBaseFlag != 0 {
			args[2] = nd.Arg2
			return args, 3, nil
		}
		return args, 2, nil
	case OpCopy, OpHostBase, OpGlobalSet, OpSpillGap, OpI32Eqz, OpI64Eqz, OpI32Clz, OpI32Ctz, OpI32Popcnt, OpI32Bswap,
		OpI64Clz, OpI64Ctz, OpI64Popcnt, OpPrefixXor,
		OpF32Abs, OpF32Neg, OpF32Ceil, OpF32Floor, OpF32Trunc, OpF32Nearest, OpF32Sqrt,
		OpF64Abs, OpF64Neg, OpF64Ceil, OpF64Floor, OpF64Trunc, OpF64Nearest, OpF64Sqrt,
		OpI32WrapI64, OpI64ExtendI32S, OpI64ExtendI32U,
		OpI32Extend8S, OpI32Extend16S, OpI64Extend8S, OpI64Extend16S, OpI64Extend32S,
		OpI32TruncF32S, OpI32TruncF32U, OpI32TruncF64S, OpI32TruncF64U,
		OpI64TruncF32S, OpI64TruncF32U, OpI64TruncF64S, OpI64TruncF64U,
		OpI32TruncSatF32S, OpI32TruncSatF32U, OpI32TruncSatF64S, OpI32TruncSatF64U,
		OpI64TruncSatF32S, OpI64TruncSatF32U, OpI64TruncSatF64S, OpI64TruncSatF64U,
		OpF32ConvertI32S, OpF32ConvertI32U, OpF32ConvertI64S, OpF32ConvertI64U,
		OpF32DemoteF64, OpF64ConvertI32S, OpF64ConvertI32U, OpF64ConvertI64S, OpF64ConvertI64U,
		OpF64PromoteF32, OpI32ReinterpretF32, OpI64ReinterpretF64, OpF32ReinterpretI32, OpF64ReinterpretI64, OpV128Unary,
		OpGCV6Decode, OpGCV6AsNonNull, OpGCV6ArrayLen, OpGCV6StructGet, OpGCV6RefTest, OpGCV6RefCast, OpGCV6ArrayAlloc:
		args[0] = nd.Arg0
		return args, 1, nil
	case OpGCV6StructAlloc:
		if nd.Arg0 != NoVal {
			args[n] = nd.Arg0
			n++
		}
		if nd.Arg1 != NoVal {
			args[n] = nd.Arg1
			n++
		}
		return args, n, nil
	default:
		args[0] = nd.Arg0
		if nd.Arg1 != NoVal {
			args[1] = nd.Arg1
			return args, 2, nil
		}
		return args, 1, nil
	}
}

// Func is the unified Tier 2/3 SSA IR container shared across amd64, arm64,
// and riscv64. All per-function slices are backed by the pooled geometric Slab.
type Func struct {
	Target         *Target
	Nodes          []Node
	Blocks         []Block
	Phis           []PhiDesc
	PhiInputs      []PhiInput
	ExtraArgs      []uint16
	TableTargets   []uint16
	RPO            []uint16
	Intervals      []Interval
	CallSites      []CallSitePos
	NParams        int
	NLocals        int
	ResultType     MachineType
	NumSpillGP     int
	NumSpillFP     int
	NumGapSlots    int
	CallSaveSlots  int
	CallSiteOf     map[uint16]int
	UsedCSGP       RegMask
	UsedCSFP       RegMask
	SIMDClobGP     RegMask
	SIMDClobFP     RegMask
	AltHomes       []AltHome
	PromotedLo32GP RegMask
	Lo32Ranges     *[32][]PosRange
	HasAnyCall     bool
	HasAnyLoop     bool
	LazyCompile    bool
	OpFlags        OpFlags
	MemMinBytes    uint64
	HasGCAlloc     bool
	HasAllocCall   bool
	HasV128        bool
	NonNullParams  uint64
	V128Consts     [][2]uint64
	Fused          []bool
	RegAllocated   bool

	// Optional vectorizable-loop predicate and cached per-header VecPlans.
	VecLoopMatcher func(f *Func, hdrID uint16) bool
	VecPlans       map[uint16]*VecPlan

	// Pooled geometric slabs reused across compilations.
	Slab    *Slab
	TmpSlab *Slab

	// Cached builder state reused across functions in the same module.
	builder   *irBuilder
	raCtrl    []irCtrlFrame
	raGVNUndo []irGVNUndo

	// Reusable regalloc / pass scratch buffers.
	RALiveIn         []uint64
	RALiveOut        []uint64
	RADef            []uint64
	RAUse            []uint64
	RAStart          []int32
	RAEnd            []int32
	RAWeight         []uint64
	RALastUse        []int32
	RAPhiTgt         []uint16
	RAPhiSrc         []uint16
	RARPOIdx         []int
	RAIdom           []int
	RADomIn          []int32
	RADomOut         []int32
	RADomHead        []int32
	RADomNext        []int32
	RADomStack       []int32
	RADirtyBlk       []bool
	RANextDirty      []bool
	RAHintReg        []Reg
	RAUseCount       []uint16
	RADefEpoch       []uint16
	RADefPool        []uint16
	RACurDefs        []uint16
	RAValStack       []uint16
	RARPOVisited     []bool
	RARPOPost        []uint16
	RADCELive        []bool
	RADCEWork        []uint16
	RACSLiveVals     []uint16
	RACSLiveOff      []uint32
	RACSLiveEnd      []uint32
	RACurLive        []uint64
	RACSByNode       []int32
	RAVisitedBlk     []bool
	RAValToCross     []uint16
	RACrossToVal     []uint16
	RADefStart       []uint32
	RADefCross       []uint16
	RADefCursor      []uint32
	RAValCrossCall   []bool
	RAValClobGP      []RegMask
	RAValClobFP      []RegMask
	RAGepFanout      []uint16
	RAGepMaxEnd      []int32
	RAGepWeight      []uint64
	RAPhiCoalesced   []bool
	RANoRemat        []bool
	RAFinalEnd       []int32
	RASpillIdx       []int32
	RAAlwaysTrap     []bool
	RAAlwaysExits    []bool
	RABlkHasCall     []bool
	RASinkTermSet    []bool
	RAColdSinkTerm   []uint16
	RAColdSinkJump   []uint16
	RAConstUses      []uint16
	RAConstInLoop    []bool
	RAInLoopEpoch    []uint32
	RAUsedOuterEpoch []uint32
	RACandEpoch      []uint32
	RABlockedEpoch   []uint32
	RAReachEpoch     []uint32
}

// AltHomeOf returns the alternate spill home for ValueID v (or AltNone).
func (f *Func) AltHomeOf(v uint16) AltHome {
	if int(v) < len(f.AltHomes) {
		return f.AltHomes[v]
	}
	return AltHome{}
}

// HasNodeHome reports whether SSA node v has any allocated home (register,
// stack spill slot, or alternate home).
func (f *Func) HasNodeHome(v uint16) bool {
	if int(v) >= len(f.Nodes) {
		return false
	}
	nd := &f.Nodes[v]
	return nd.PhysReg != RegNone || nd.HomeSlot != NoSlot || f.AltHomeOf(v).Kind != AltNone
}

// CachedTypeKey returns the structural type key for typeIdx, using the
// builder's module cache when available.
func (f *Func) CachedTypeKey(m *wasm.Module, typeIdx uint32) (uint64, bool) {
	if f.builder != nil && f.builder.m == m {
		return f.builder.cachedTypeKey(typeIdx)
	}
	return m.StructuralTypeKeyChecked(typeIdx)
}

// IsLo32Protected reports whether physical GP register r carries a live hi32
// packed value at program position pos.
func (f *Func) IsLo32Protected(r Reg, pos int32) bool {
	if !f.PromotedLo32GP.Has(r) || f.Lo32Ranges == nil || int(r) >= len(f.Lo32Ranges) {
		return false
	}
	for _, pr := range f.Lo32Ranges[r] {
		if pos >= pr.Start && pos <= pr.End {
			return true
		}
	}
	return false
}

// InvalidateVecPlans marks every block's attached VecPlan stale after an IR
// pass mutates loop blocks or nodes.
func (f *Func) InvalidateVecPlans() {
	for i := range f.Blocks {
		f.Blocks[i].HasVecPlan = false
	}
	if f.VecPlans != nil {
		clear(f.VecPlans)
	}
}

// IsVectorizableLoop reports whether loop header hdrID has a matched VecPlan
// or satisfies the backend's attached VecLoopMatcher.
func (f *Func) IsVectorizableLoop(hdrID uint16) bool {
	if int(hdrID) < len(f.Blocks) && f.Blocks[hdrID].HasVecPlan {
		return true
	}
	if f.VecLoopMatcher != nil {
		return f.VecLoopMatcher(f, hdrID)
	}
	return f.MatchVecPlan(hdrID) != nil
}

var funcPool = sync.Pool{
	New: func() any {
		return &Func{Blocks: make([]Block, 0, 64)}
	},
}

var funcFastSlot struct {
	mu    sync.Mutex
	funcs []*Func
}

func clearFuncSlices(f *Func) {
	if cap(f.Blocks) > 0 {
		allBlks := f.Blocks[:cap(f.Blocks)]
		for i := range allBlks {
			allBlks[i].Preds = nil
			allBlks[i].Nodes = nil
			allBlks[i].Phis = nil
		}
	}
	f.Nodes = nil
	f.Phis = nil
	f.PhiInputs = nil
	f.ExtraArgs = nil
	f.TableTargets = nil
	f.RPO = nil
	f.Intervals = nil
	f.CallSites = nil
	f.V128Consts = nil
	f.AltHomes = nil
	f.Fused = nil
	f.RALiveIn = nil
	f.RALiveOut = nil
	f.RADef = nil
	f.RAUse = nil
	f.RAStart = nil
	f.RAEnd = nil
	f.RAWeight = nil
	f.RALastUse = nil
	f.RAPhiTgt = nil
	f.RAPhiSrc = nil
	f.RARPOIdx = nil
	f.RAIdom = nil
	f.RADomIn = nil
	f.RADomOut = nil
	f.RADomHead = nil
	f.RADomNext = nil
	f.RADomStack = nil
	f.RADirtyBlk = nil
	f.RANextDirty = nil
	f.RAHintReg = nil
	f.RAUseCount = nil
	f.RADefEpoch = nil
	f.RADefPool = nil
	f.RACurDefs = nil
	f.RAValStack = nil
	f.RARPOVisited = nil
	f.RARPOPost = nil
	f.RADCELive = nil
	f.RADCEWork = nil
	f.RACSLiveVals = nil
	f.RACSLiveOff = nil
	f.RACSLiveEnd = nil
	f.RACurLive = nil
	f.RACSByNode = nil
	f.RAVisitedBlk = nil
	f.RAValToCross = nil
	f.RACrossToVal = nil
	f.RADefStart = nil
	f.RADefCross = nil
	f.RADefCursor = nil
	f.RAValCrossCall = nil
	f.RAValClobGP = nil
	f.RAValClobFP = nil
	f.RAGepFanout = nil
	f.RAGepMaxEnd = nil
	f.RAGepWeight = nil
	f.RAPhiCoalesced = nil
	f.RANoRemat = nil
	f.RAFinalEnd = nil
	f.RASpillIdx = nil
	f.RAAlwaysTrap = nil
	f.RAAlwaysExits = nil
	f.RABlkHasCall = nil
	f.RASinkTermSet = nil
	f.RAColdSinkTerm = nil
	f.RAColdSinkJump = nil
	f.RAConstUses = nil
	f.RAConstInLoop = nil
	f.RAInLoopEpoch = nil
	f.RAUsedOuterEpoch = nil
	f.RACandEpoch = nil
	f.RABlockedEpoch = nil
	f.RAReachEpoch = nil
	f.raGVNUndo = nil
	if cap(f.raCtrl) > 0 {
		allCtrl := f.raCtrl[:cap(f.raCtrl)]
		for i := range allCtrl {
			allCtrl[i].ifEntryDef = nil
			allCtrl[i].loopPhis = nil
			allCtrl[i].incoming = nil
		}
		f.raCtrl = f.raCtrl[:0]
	}
}

// AppendPhiInputAlloc appends (pred, val) to phi phiIdx, reallocating from Slab
// when the inline PhiInputs capacity is exhausted.
func (f *Func) AppendPhiInputAlloc(phiIdx uint16, pred, val uint16) {
	ph := &f.Phis[phiIdx]
	if ph.InCount < ph.InCap {
		f.PhiInputs[ph.InStart+uint32(ph.InCount)] = PhiInput{Pred: pred, Val: val}
		ph.InCount++
		return
	}
	newCap := ph.InCap * 2
	if newCap < 4 {
		newCap = 4
	}
	newStart := uint32(len(f.PhiInputs))
	for k := uint16(0); k < ph.InCount; k++ {
		f.PhiInputs = append(f.PhiInputs, f.PhiInputs[ph.InStart+uint32(k)])
	}
	f.PhiInputs = append(f.PhiInputs, PhiInput{Pred: pred, Val: val})
	for k := ph.InCount + 1; k < newCap; k++ {
		f.PhiInputs = append(f.PhiInputs, PhiInput{})
	}
	ph.InStart = newStart
	ph.InCount++
	ph.InCap = newCap
}

// AcquireFunc returns a cleanly reset pooled Func backed by geometric slabs.
func AcquireFunc() *Func {
	funcFastSlot.mu.Lock()
	var f *Func
	if n := len(funcFastSlot.funcs); n > 0 {
		f = funcFastSlot.funcs[n-1]
		funcFastSlot.funcs[n-1] = nil
		funcFastSlot.funcs = funcFastSlot.funcs[:n-1]
	}
	funcFastSlot.mu.Unlock()
	if f == nil {
		f = funcPool.Get().(*Func)
	}
	return ResetFunc(f)
}

// ResetFunc resets f in place for compiling another function without releasing slabs.
func ResetFunc(f *Func) *Func {
	clearFuncSlices(f)
	if f.Slab == nil || f.TmpSlab == nil {
		if f.Slab != nil || f.TmpSlab != nil {
			ReleaseSlabPair(f.Slab, f.TmpSlab)
		}
		f.Slab, f.TmpSlab = AcquireSlabPair()
	} else {
		f.Slab.Reset()
		f.TmpSlab.Reset()
	}
	f.Blocks = f.Blocks[:0]
	f.NParams = 0
	f.NLocals = 0
	f.ResultType = MtNone
	f.NumSpillGP = 0
	f.NumSpillFP = 0
	f.NumGapSlots = 0
	f.CallSaveSlots = 0
	f.CallSiteOf = nil
	f.UsedCSGP = 0
	f.UsedCSFP = 0
	f.SIMDClobGP = 0
	f.SIMDClobFP = 0
	f.RegAllocated = false
	f.VecLoopMatcher = nil
	if f.VecPlans != nil {
		clear(f.VecPlans)
	}
	if f.PromotedLo32GP != 0 {
		f.PromotedLo32GP = 0
		if f.Lo32Ranges != nil {
			for i := range f.Lo32Ranges {
				f.Lo32Ranges[i] = f.Lo32Ranges[i][:0]
			}
		}
	}
	f.HasAnyCall = false
	f.HasAnyLoop = false
	f.LazyCompile = false
	f.OpFlags = 0
	f.MemMinBytes = 0
	f.HasGCAlloc = false
	f.HasAllocCall = false
	f.HasV128 = false
	f.NonNullParams = 0
	return f
}

// ReleaseFunc returns f and its slabs to the pool.
func ReleaseFunc(f *Func) {
	if f == nil {
		return
	}
	clearFuncSlices(f)
	if f.Slab != nil || f.TmpSlab != nil {
		ReleaseSlabPair(f.Slab, f.TmpSlab)
		f.Slab = nil
		f.TmpSlab = nil
	}
	f.CallSiteOf = nil
	f.Target = nil
	f.VecLoopMatcher = nil
	f.VecPlans = nil
	if f.builder != nil {
		*f.builder = irBuilder{}
	}
	f.raCtrl = nil
	f.Blocks = f.Blocks[:0]
	if cap(f.Blocks) > 1024 {
		f.Blocks = nil
	}
	maxKeep := slabPoolMax()
	funcFastSlot.mu.Lock()
	if len(funcFastSlot.funcs) < maxKeep {
		funcFastSlot.funcs = append(funcFastSlot.funcs, f)
		funcFastSlot.mu.Unlock()
		return
	}
	funcFastSlot.mu.Unlock()
	funcPool.Put(f)
}
