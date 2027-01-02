// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"os"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/t2"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

var railIREnabled = os.Getenv("WAGO_ARM64_NO_RAILIR") != "1"

var errRailIRFallback = t2.ErrFallback

const (
	railIRMaxNodes  = t2.MaxNodes
	railIRMaxBlocks = t2.MaxBlocks
	railIRMaxLocals = t2.MaxLocals
	railIRNoVal     = t2.NoVal
	railIRNoBlock   = t2.NoBlock
	railIRNoSlot    = t2.NoSlot
)

type (
	irFunc        = t2.Func
	irNode        = t2.Node
	irBlock       = t2.Block
	irOp          = t2.Op
	irPhiDesc     = t2.PhiDesc
	irPhiInput    = t2.PhiInput
	irTermKind    = t2.TermKind
	irInterval    = t2.Interval
	irCallSitePos = t2.CallSitePos
	irAltHome     = t2.AltHome
	irAltHomeKind = t2.AltHomeKind
	irPosRange    = t2.PosRange
	irMachineType = t2.MachineType
)

const (
	irTermNone     = t2.TermNone
	irTermJump     = t2.TermJump
	irTermBranch   = t2.TermBranch
	irTermBrTable  = t2.TermBrTable
	irTermReturn   = t2.TermReturn
	irTermTrap     = t2.TermTrap
	irTermTailCall = t2.TermTailCall

	irAltNone     = t2.AltNone
	irAltHi32     = t2.AltHi32
	irAltFPScalar = t2.AltFPScalar
	irAltFPLane32 = t2.AltFPLane32
	irAltFPLane64 = t2.AltFPLane64

	irMemI32             = t2.MemI32
	irMemI64             = t2.MemI64
	irMemF32             = t2.MemF32
	irMemF64             = t2.MemF64
	irMemI8S             = t2.MemI8S
	irMemI8U             = t2.MemI8U
	irMemI16S            = t2.MemI16S
	irMemI16U            = t2.MemI16U
	irMemI32S            = t2.MemI32S
	irMemI32U            = t2.MemI32U
	irMemV128            = t2.MemV128
	irMemV128Load8x8S    = t2.MemV128Load8x8S
	irMemV128Load8x8U    = t2.MemV128Load8x8U
	irMemV128Load16x4S   = t2.MemV128Load16x4S
	irMemV128Load16x4U   = t2.MemV128Load16x4U
	irMemV128Load32x2S   = t2.MemV128Load32x2S
	irMemV128Load32x2U   = t2.MemV128Load32x2U
	irMemV128Load8Splat  = t2.MemV128Load8Splat
	irMemV128Load16Splat = t2.MemV128Load16Splat
	irMemV128Load32Splat = t2.MemV128Load32Splat
	irMemV128Load64Splat = t2.MemV128Load64Splat
	irMemV128Load32Zero  = t2.MemV128Load32Zero
	irMemV128Load64Zero  = t2.MemV128Load64Zero
	irMemV128Store64     = t2.MemV128Store64
	irMemHostBaseFlag    = t2.MemHostBaseFlag
	irMemConstBaseFlag   = t2.MemConstBaseFlag
	irMemScaledIdxFlag   = t2.MemScaledIdxFlag
	irMemRefBarrierFlag  = t2.MemRefBarrierFlag
	irMemFlagMask        = t2.MemFlagMask

	irV128SubBitmaskPair     = t2.V128SubBitmaskPair
	irV128SubBitmaskReduce64 = t2.V128SubBitmaskReduce64
	irV128SubBitmaskReduce32 = t2.V128SubBitmaskReduce32
	irFlagMem                = t2.FlagMem
)

var sigFitsRailIRWrapperABI = t2.SigFitsWrapperABI

// AltHomeAuditStats preserves compatibility with alt_home_arm64_test.go.
type AltHomeAuditStats struct{}

func (*AltHomeAuditStats) Reset()          {}
func (*AltHomeAuditStats) Summary() string { return "alt-home=off" }

var GlobalAltHomeAudit AltHomeAuditStats

type moduleTierPlan = t2.ModuleTierPlan

const tierT1 = t2.TierT1

func planARM64ModuleTiers(m *wasm.Module, allHints []funcHints, hostAdapters []bool, hasStartConsts bool, optLevel shared.OptimizationLevel) moduleTierPlan {
	n := len(m.Code)
	if optLevel == shared.OptNone || optLevel == shared.OptFastCompile {
		tiers := make([]t2.Tier, n)
		for i := range tiers {
			tiers[i] = t2.TierT1
		}
		return moduleTierPlan{Tiers: tiers, T1Funcs: n}
	}
	infos, routeArena := t2.NewRouteInfos(n)
	if routeArena != nil {
		defer routeArena.Close()
	}
	forceAll := os.Getenv("WAGO_RAILIR_FORCE_ALL") == "1" || optLevel == shared.OptMaxSpeed || optLevel == shared.OptBalanced
	for i := 0; i < n; i++ {
		h := &allHints[i]
		bl := len(m.Code[i].BodyBytes)
		var rf t2.FuncRouteFlags
		if h.hasFuncEHOps() || bl > 81920 || int(h.localCount) > railIRMaxLocals {
			rf |= t2.RouteDisqualified
		}
		if hasStartConsts && h.flags.has(hintHasInlineLoopCall) && h.flags.has(hintHasControlFlow) {
			rf |= t2.RouteHotLeaf
		}
		if h.flags.has(hintHasLoop) {
			rf |= t2.RouteHasLoop
			if h.hasNestedLoop() {
				rf |= t2.RouteNestedLoop
			}
		}
		if h.memOps&(1<<31) != 0 {
			rf |= t2.RouteHasLoopMem
		}
		if h.flags.has(hintHasCall) {
			rf |= t2.RouteHasCall
		}
		if h.flags.has(hintHasNonDirectCall) {
			rf |= t2.RouteHasNonDirectCall
		}
		if h.flags.has(hintCallsImport) {
			rf |= t2.RouteCallsImport
		}
		if h.flags.has(hintCallsSelf) {
			rf |= t2.RouteCallsSelf
		}
		if h.flags.has(hintHasInlineLoopCall) {
			rf |= t2.RouteCalledInLoop
		}
		if h.immediateFreeOps&vectorConstHintMask != 0 {
			rf |= t2.RouteHasSIMD
		}
		if h.flags.has(hintHasFloatConst) {
			rf |= t2.RouteHasFloat
		}
		if h.flags.has(hintHasControlFlow) {
			rf |= t2.RouteHasControlFlow
		}
		if i < len(hostAdapters) && hostAdapters[i] {
			rf |= t2.RouteHostAdapter
		}
		infos[i] = t2.FuncRouteInfo{
			BodyLen:    uint32(bl),
			NLocals:    t2.ClampU16(int(h.localCount)),
			ImmFreeOps: t2.ClampU16(int(h.immediateFreeOps & immediateFreeOpCountMask)),
			CallSites:  t2.ClampU16(int(h.callRelocSites & callRelocSiteCountMask)),
			Flags:      rf,
		}
	}
	if !forceAll && n > 96 {
		t2.MarkExportHot(m, infos)
	}
	return t2.PlanModuleTiersWithScratch(infos, forceAll, routeArena)
}

const (
	irNop               = t2.OpNop
	irParam             = t2.OpParam
	irPhi               = t2.OpPhi
	irCopy              = t2.OpCopy
	irHostBase          = t2.OpHostBase
	irHostConstBase     = t2.OpHostConstBase
	irSpillGap          = t2.OpSpillGap
	irReloadGap         = t2.OpReloadGap
	irConstI32          = t2.OpConstI32
	irConstI64          = t2.OpConstI64
	irConstF32          = t2.OpConstF32
	irConstF64          = t2.OpConstF64
	irI32Eqz            = t2.OpI32Eqz
	irI64Eqz            = t2.OpI64Eqz
	irI32Clz            = t2.OpI32Clz
	irI32Ctz            = t2.OpI32Ctz
	irI32Popcnt         = t2.OpI32Popcnt
	irI32Bswap          = t2.OpI32Bswap
	irI64Bswap          = t2.OpI64Bswap
	irI64Clz            = t2.OpI64Clz
	irI64Ctz            = t2.OpI64Ctz
	irI64Popcnt         = t2.OpI64Popcnt
	irPrefixXor         = t2.OpPrefixXor
	irI32Add            = t2.OpI32Add
	irI32Sub            = t2.OpI32Sub
	irI32Mul            = t2.OpI32Mul
	irI32Umulh          = t2.OpI32Umulh
	irI32Smulh          = t2.OpI32Smulh
	irI32DivS           = t2.OpI32DivS
	irI32DivU           = t2.OpI32DivU
	irI32RemS           = t2.OpI32RemS
	irI32RemU           = t2.OpI32RemU
	irI32MulDivCheck    = t2.OpI32MulDivCheck
	irI32And            = t2.OpI32And
	irI32Or             = t2.OpI32Or
	irI32Xor            = t2.OpI32Xor
	irI32Shl            = t2.OpI32Shl
	irI32ShrS           = t2.OpI32ShrS
	irI32ShrU           = t2.OpI32ShrU
	irI32Rotl           = t2.OpI32Rotl
	irI32Rotr           = t2.OpI32Rotr
	irI64Add            = t2.OpI64Add
	irI64Sub            = t2.OpI64Sub
	irI64Mul            = t2.OpI64Mul
	irI64Umulh          = t2.OpI64Umulh
	irI64Smulh          = t2.OpI64Smulh
	irI64DivS           = t2.OpI64DivS
	irI64DivU           = t2.OpI64DivU
	irI64RemS           = t2.OpI64RemS
	irI64RemU           = t2.OpI64RemU
	irI64MulDivCheck    = t2.OpI64MulDivCheck
	irI64And            = t2.OpI64And
	irI64Or             = t2.OpI64Or
	irI64Xor            = t2.OpI64Xor
	irI64Shl            = t2.OpI64Shl
	irI64ShrS           = t2.OpI64ShrS
	irI64ShrU           = t2.OpI64ShrU
	irI64Rotl           = t2.OpI64Rotl
	irI64Rotr           = t2.OpI64Rotr
	irI32Eq             = t2.OpI32Eq
	irI32Ne             = t2.OpI32Ne
	irI32LtS            = t2.OpI32LtS
	irI32LtU            = t2.OpI32LtU
	irI32GtS            = t2.OpI32GtS
	irI32GtU            = t2.OpI32GtU
	irI32LeS            = t2.OpI32LeS
	irI32LeU            = t2.OpI32LeU
	irI32GeS            = t2.OpI32GeS
	irI32GeU            = t2.OpI32GeU
	irI64Eq             = t2.OpI64Eq
	irI64Ne             = t2.OpI64Ne
	irI64LtS            = t2.OpI64LtS
	irI64LtU            = t2.OpI64LtU
	irI64GtS            = t2.OpI64GtS
	irI64GtU            = t2.OpI64GtU
	irI64LeS            = t2.OpI64LeS
	irI64LeU            = t2.OpI64LeU
	irI64GeS            = t2.OpI64GeS
	irI64GeU            = t2.OpI64GeU
	irF32Abs            = t2.OpF32Abs
	irF32Neg            = t2.OpF32Neg
	irF32Ceil           = t2.OpF32Ceil
	irF32Floor          = t2.OpF32Floor
	irF32Trunc          = t2.OpF32Trunc
	irF32Nearest        = t2.OpF32Nearest
	irF32Sqrt           = t2.OpF32Sqrt
	irF64Abs            = t2.OpF64Abs
	irF64Neg            = t2.OpF64Neg
	irF64Ceil           = t2.OpF64Ceil
	irF64Floor          = t2.OpF64Floor
	irF64Trunc          = t2.OpF64Trunc
	irF64Nearest        = t2.OpF64Nearest
	irF64Sqrt           = t2.OpF64Sqrt
	irF32Add            = t2.OpF32Add
	irF32Sub            = t2.OpF32Sub
	irF32Mul            = t2.OpF32Mul
	irF32Div            = t2.OpF32Div
	irF32Min            = t2.OpF32Min
	irF32Max            = t2.OpF32Max
	irF32Copysign       = t2.OpF32Copysign
	irF64Add            = t2.OpF64Add
	irF64Sub            = t2.OpF64Sub
	irF64Mul            = t2.OpF64Mul
	irF64Div            = t2.OpF64Div
	irF64Min            = t2.OpF64Min
	irF64Max            = t2.OpF64Max
	irF64Copysign       = t2.OpF64Copysign
	irF32Eq             = t2.OpF32Eq
	irF32Ne             = t2.OpF32Ne
	irF32Lt             = t2.OpF32Lt
	irF32Gt             = t2.OpF32Gt
	irF32Le             = t2.OpF32Le
	irF32Ge             = t2.OpF32Ge
	irF64Eq             = t2.OpF64Eq
	irF64Ne             = t2.OpF64Ne
	irF64Lt             = t2.OpF64Lt
	irF64Gt             = t2.OpF64Gt
	irF64Le             = t2.OpF64Le
	irF64Ge             = t2.OpF64Ge
	irI32WrapI64        = t2.OpI32WrapI64
	irI64ExtendI32S     = t2.OpI64ExtendI32S
	irI64ExtendI32U     = t2.OpI64ExtendI32U
	irI32Extend8S       = t2.OpI32Extend8S
	irI32Extend16S      = t2.OpI32Extend16S
	irI64Extend8S       = t2.OpI64Extend8S
	irI64Extend16S      = t2.OpI64Extend16S
	irI64Extend32S      = t2.OpI64Extend32S
	irI32TruncF32S      = t2.OpI32TruncF32S
	irI32TruncF32U      = t2.OpI32TruncF32U
	irI32TruncF64S      = t2.OpI32TruncF64S
	irI32TruncF64U      = t2.OpI32TruncF64U
	irI64TruncF32S      = t2.OpI64TruncF32S
	irI64TruncF32U      = t2.OpI64TruncF32U
	irI64TruncF64S      = t2.OpI64TruncF64S
	irI64TruncF64U      = t2.OpI64TruncF64U
	irI32TruncSatF32S   = t2.OpI32TruncSatF32S
	irI32TruncSatF32U   = t2.OpI32TruncSatF32U
	irI32TruncSatF64S   = t2.OpI32TruncSatF64S
	irI32TruncSatF64U   = t2.OpI32TruncSatF64U
	irI64TruncSatF32S   = t2.OpI64TruncSatF32S
	irI64TruncSatF32U   = t2.OpI64TruncSatF32U
	irI64TruncSatF64S   = t2.OpI64TruncSatF64S
	irI64TruncSatF64U   = t2.OpI64TruncSatF64U
	irF32ConvertI32S    = t2.OpF32ConvertI32S
	irF32ConvertI32U    = t2.OpF32ConvertI32U
	irF32ConvertI64S    = t2.OpF32ConvertI64S
	irF32ConvertI64U    = t2.OpF32ConvertI64U
	irF32DemoteF64      = t2.OpF32DemoteF64
	irF64ConvertI32S    = t2.OpF64ConvertI32S
	irF64ConvertI32U    = t2.OpF64ConvertI32U
	irF64ConvertI64S    = t2.OpF64ConvertI64S
	irF64ConvertI64U    = t2.OpF64ConvertI64U
	irF64PromoteF32     = t2.OpF64PromoteF32
	irI32ReinterpretF32 = t2.OpI32ReinterpretF32
	irI64ReinterpretF64 = t2.OpI64ReinterpretF64
	irF32ReinterpretI32 = t2.OpF32ReinterpretI32
	irF64ReinterpretI64 = t2.OpF64ReinterpretI64
	irSelect            = t2.OpSelect
	irGlobalGet         = t2.OpGlobalGet
	irGlobalSet         = t2.OpGlobalSet
	irTableGet          = t2.OpTableGet
	irTableSet          = t2.OpTableSet
	irMemSize           = t2.OpMemSize
	irMemGrow           = t2.OpMemGrow
	irLoad              = t2.OpLoad
	irStore             = t2.OpStore
	irMemCopy           = t2.OpMemCopy
	irMemFill           = t2.OpMemFill
	irCall              = t2.OpCall
	irCallIndirect      = t2.OpCallIndirect
	irTailCall          = t2.OpTailCall
	irResult            = t2.OpResult
	irReturn            = t2.OpReturn
	irUnreachable       = t2.OpUnreachable
	irThrow             = t2.OpThrow
	irGCV6Decode        = t2.OpGCV6Decode
	irGCV6AsNonNull     = t2.OpGCV6AsNonNull
	irGCV6ArrayLen      = t2.OpGCV6ArrayLen
	irGCV6BoundsCheck   = t2.OpGCV6BoundsCheck
	irGCV6StructGet     = t2.OpGCV6StructGet
	irGCV6StructSet     = t2.OpGCV6StructSet
	irGCV6ArrayLoad     = t2.OpGCV6ArrayLoad
	irGCV6ElemAddr      = t2.OpGCV6ElemAddr
	irGCV6RefTest       = t2.OpGCV6RefTest
	irGCV6RefCast       = t2.OpGCV6RefCast
	irGCV6TypeHeader    = t2.OpGCV6TypeHeader
	irGCV6StructAlloc   = t2.OpGCV6StructAlloc
	irGCV6ArrayAlloc    = t2.OpGCV6ArrayAlloc
	irGCV6RefFunc       = t2.OpGCV6RefFunc
	irConstV128         = t2.OpConstV128
	irV128Unary         = t2.OpV128Unary
	irV128Binary        = t2.OpV128Binary
	irV128Ternary       = t2.OpV128Ternary
)

func acquireIRFunc() *t2.Func         { return t2.AcquireFunc() }
func resetIRFunc(f *t2.Func) *t2.Func { return t2.ResetFunc(f) }
func releaseIRFunc(f *t2.Func)        { t2.ReleaseFunc(f) }

func irArenaMake[T any](s *t2.Slab, n int) []T       { return t2.SlabMake[T](s, n) }
func irArenaMakeNoZero[T any](s *t2.Slab, n int) []T { return t2.SlabMakeNoZero[T](s, n) }
func irArenaCap[T any](s *t2.Slab, c int) []T        { return t2.SlabCap[T](s, c) }

func irIsFPBank(t t2.MachineType) bool { return t.IsFPBank() }
func irIsV128CondOp(nd *t2.Node) bool  { return t2.IsV128CondOp(nd) }
func invertIntCmpOp(op t2.Op) t2.Op    { return t2.InvertIntCmpOp(op) }
func swapIntCmpOp(op t2.Op) t2.Op      { return t2.SwapIntCmpOp(op) }

func arm64VecLoopMatcher(f *t2.Func, hdrID uint16) bool {
	hasLoad, hasStore := f.LoopVecEligible(hdrID)
	if !hasLoad && !hasStore {
		return false
	}
	return dispatchColdVecMatch(f, hdrID, hasLoad, hasStore)
}

func toT2ModGlobalsInto(dst []t2.ModuleGlobalPin, src []moduleGlobalPin) []t2.ModuleGlobalPin {
	if len(src) == 0 {
		return nil
	}
	if cap(dst) < len(src) {
		dst = make([]t2.ModuleGlobalPin, len(src))
	} else {
		dst = dst[:len(src)]
	}
	for i, g := range src {
		dst[i] = t2.ModuleGlobalPin{Global: g.global, Reg: t2.Reg(g.reg)}
	}
	return dst
}
