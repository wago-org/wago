// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"errors"
	"os"
	"sync"

	coreruntime "github.com/wago-org/wago/src/core/runtime"
)

var railIREnabled = os.Getenv("WAGO_AMD64_NO_RAILIR") != "1"

type irCalleeClobber struct {
	gp               regMask
	fp               regMask
	writtenGlobals   uint64
	valid            bool
	globalsValid     bool
	writesHighGlobal bool
}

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

	// Integer binary
	irI32Add
	irI32Sub
	irI32Mul
	irI32Umulh
	irI32Smulh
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
	irConstLUT32   // PC-relative constant i32 lookup table: arg0=idx, imm32=lutIdx (clamps >=count to count)
	irMemScanI32   // SIMD contiguous i32 array search: arg0=rhsA?, arg1=rhsB?, arg2=base?, imm32=scanIdx
	irMemVecAddI32 // SIMD contiguous i32 array add: arg0=base?, arg1=delta?, imm32=vecAddIdx
)

// Load/store sub-kinds encoded in irNode.sub.
const (
	irMemI32  uint8 = 0 // 4B
	irMemI64  uint8 = 1 // 8B
	irMemF32  uint8 = 2 // 4B float
	irMemF64  uint8 = 3 // 8B float
	irMemI8S  uint8 = 4 // 1B signed
	irMemI8U  uint8 = 5 // 1B unsigned
	irMemI16S uint8 = 6 // 2B signed
	irMemI16U uint8 = 7 // 2B unsigned
	irMemI32S uint8 = 8 // 4B signed -> i64
	irMemI32U uint8 = 9 // 4B unsigned -> i64
	// Flags OR'd into irNode.sub for hoisted host bases and SIB scale (1/2/4/8).
	irMemHostBaseFlag  uint8 = 0x80 // arg0 is irHostBase (X26 + UXTW(addr)), imm32 is disp
	irMemConstBaseFlag uint8 = 0x40 // arg2 is irHostConstBase (X26 + offset), arg0 is i32 index
	irMemScaleShift    uint8 = 4    // 2-bit SIB scale (0=*1, 1=*2, 2=*4, 3=*8)
	irMemScaleMask     uint8 = 0x30
	irMemFlagMask      uint8 = 0xF0
)

func (op irOp) isPure() bool {
	switch op {
	case irGlobalSet, irStore, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32, irCall, irCallIndirect, irUnreachable,
		irSpillGap, irReloadGap,
		irI32DivS, irI32DivU, irI32RemS, irI32RemU, irI32MulDivCheck,
		irI64DivS, irI64DivU, irI64RemS, irI64RemU, irI64MulDivCheck,
		irI32TruncF32S, irI32TruncF32U, irI32TruncF64S, irI32TruncF64U,
		irI64TruncF32S, irI64TruncF32U, irI64TruncF64S, irI64TruncF64U,
		irLoad, irGlobalGet, irMemSize, irMemGrow:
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
	case irNop, irGlobalSet, irStore, irMemCopy, irMemFill, irMemVecAddI32, irUnreachable, irSpillGap:
		return false
	default:
		return true
	}
}

type irNode struct {
	op       irOp
	typ      machineType
	sub      uint8  // mem kind or flags
	dead     bool   // marked dead by DCE
	remat    bool   // true if constant is rematerialized at uses (no reg/slot)
	arg0     uint16 // ValueID or extraArgs start or phiIdx
	arg1     uint16 // ValueID or extraArgs count
	arg2     uint16 // ValueID (for irSelect)
	block    uint16 // owning block ID
	imm32    uint32 // offset / globalIdx / calleeIdx / paramIdx
	imm64    uint64 // constant bits
	physReg  Reg    // allocated physical register (or regNone if spilled/remat)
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

const (
	irAluNeedOF uint8 = 1 // irI32Add/irI64Add/irI32Sub/irI64Sub: must set OF (no LEA) for irBlock.termOvf
)

type irBlock struct {
	id            uint16
	loopDepth     uint8
	isLoopHdr     bool
	termOvf       bool   // irTermBranch tests OF (condO) produced by termCond (irI32Add/Sub/irI64Add/Sub)
	loopEndBlk    uint16 // for loop headers: last block in loop body (inclusive)
	idom          uint16
	preds         []uint16
	nodes         []uint16 // ordered ValueIDs emitted in this block
	phis          []uint16 // ordered ValueIDs of irPhi nodes in this block
	term          irTermKind
	termCond      uint16 // ValueID for irTermBranch / irTermBrTable / irTermReturn
	succ0         uint16 // true target / jump target / br_table default
	succ1         uint16 // false target (for irTermBranch)
	tableStart    uint32 // start in fn.tableTargets
	tableCount    uint32
	startPos      int32 // linear regalloc start pos
	endPos        int32 // linear regalloc end pos
	codeOff       int   // emitted byte offset
	loopScalarOff int
	loopLiveGP    regMask // GP regs live during loop header block (populated at end of runRegAlloc)
	loopLiveFP    regMask // FP/XMM regs (including altHomes) live during loop header block
	loopEntryFP   regMask // FP/XMM regs (including altHomes) live at entry to loop header block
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
	lastMatch bool   // true: highest matching k (bsr); false: lowest matching k (bsf)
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
		irI32Add, irI32Mul, irI32And, irI32Or, irI32Xor,
		irI64Add, irI64Mul, irI64And, irI64Or, irI64Xor,
		irF32Add, irF32Mul, irF64Add, irF64Mul,
	} {
		irCSEOpKind[op] = 2
	}
	for _, op := range []irOp{
		irI32Sub, irI32Shl, irI32ShrS, irI32ShrU, irI32Rotl, irI32Rotr,
		irI64Sub, irI64Shl, irI64ShrS, irI64ShrU, irI64Rotl, irI64Rotr,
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
	nodes         []irNode
	blocks        []irBlock
	phis          []irPhiDesc
	phiInputs     []irPhiInput
	extraArgs     []uint16
	tableTargets  []uint16
	constLUTs     []irConstLUT
	constLUTVals  []int32
	memScans      []irMemScanDesc
	memVecAdds    []irMemVecAddDesc
	rpo           []uint16 // blocks in RPO order
	intervals     []irInterval
	callSites     []irCallSitePos
	nParams       int
	nLocals       int
	resultType    machineType // mtNone for void
	numSpillGP    int
	numSpillFP    int
	numGapSlots   int
	callSaveSlots int
	callSiteOf    map[uint16]int
	usedCSGP      regMask
	usedCSFP      regMask
	hasAnyCall    bool
	hasAnyLoop    bool
	lazyCompile   bool
	opFlags       irOpFlags
	memMinBytes   uint64

	// Pooled scratch buffers reused across compilations (zero per-function heap allocs).
	raLiveIn     []uint64
	raLiveOut    []uint64
	raDef        []uint64
	raUse        []uint64
	raStart      []int32
	raEnd        []int32
	raWeight     []uint64
	raLastUse    []int32
	raPhiTgt     []uint16
	raPhiSrc     []uint16
	raRPOIdx     []int
	raIdom       []int
	raHintReg    []Reg
	raUseCount   []uint16
	raDefEpoch   []uint16
	raDefPool    []uint16
	raCSLive     []uint64
	raCurLive    []uint64
	raCSByNode   []int32
	raVisitedBlk []bool
	raValToCross []uint16
	raCrossToVal []uint16
	fused        []bool

	// Additional pooled scratch for RPO, DCE, and emitter.
	raAlwaysTrap    []bool
	raRPOVisited    []bool
	raRPOPost       []uint16
	raRPOStack      []irRPOFrame
	raDCELive       []bool
	raDCEWork       []uint16
	raConstUses     []uint16
	raConstInLoop   []bool
	emBranchPatches []irBranchPatch
	emTablePatches  []irTablePatch
	emColdStubs     []irColdEdgeStub
	emGPMoves0      []irParMove
	emFPMoves0      []irParMove
	altHomes        []irAltHome
	simdClobGP      regMask
	simdClobFP      regMask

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
	f.raHintReg = nil
	f.raUseCount = nil
	f.raDefEpoch = nil
	f.raDefPool = nil
	f.raCSLive = nil
	f.raCurLive = nil
	f.raCSByNode = nil
	f.raVisitedBlk = nil
	f.raValToCross = nil
	f.raCrossToVal = nil
	f.fused = nil
	f.raAlwaysTrap = nil
	f.raRPOVisited = nil
	f.raRPOPost = nil
	f.raRPOStack = nil
	f.raDCELive = nil
	f.raDCEWork = nil
	f.raConstUses = nil
	f.raConstInLoop = nil
	f.emBranchPatches = nil
	f.emTablePatches = nil
	f.emColdStubs = nil
	f.emGPMoves0 = nil
	f.emFPMoves0 = nil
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
	for i := range f.blocks {
		f.blocks[i].preds = f.blocks[i].preds[:0]
		f.blocks[i].nodes = f.blocks[i].nodes[:0]
		f.blocks[i].phis = f.blocks[i].phis[:0]
	}
	f.blocks = f.blocks[:0]
	f.constLUTs = f.constLUTs[:0]
	f.constLUTVals = f.constLUTVals[:0]
	f.memScans = f.memScans[:0]
	f.memVecAdds = f.memVecAdds[:0]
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
	f.simdClobGP = 0
	f.simdClobFP = 0
	f.hasAnyCall = false
	f.hasAnyLoop = false
	f.lazyCompile = false
	f.opFlags = 0
	f.memMinBytes = 0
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

func (f *irFunc) nodeArgs(nd *irNode) (args [3]uint16, n int, extra []uint16) {
	switch nd.op {
	case irCall:
		return args, 0, f.extraArgs[nd.arg0 : nd.arg0+nd.arg1]
	case irCallIndirect:
		args[0] = nd.arg2
		return args, 1, f.extraArgs[nd.arg0 : nd.arg0+nd.arg1]
	case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
		args[0] = nd.arg0
		args[1] = nd.arg1
		args[2] = nd.arg2
		return args, 3, nil
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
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
		irI64Clz, irI64Ctz, irI64Popcnt,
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
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
		args[0] = nd.arg0
		return args, 1, nil
	default:
		args[0] = nd.arg0
		if nd.arg1 != railIRNoVal {
			args[1] = nd.arg1
			return args, 2, nil
		}
		return args, 1, nil
	}
}

func (f *irFunc) remapNodeArgs(nd *irNode, fn func(uint16) uint16) {
	switch nd.op {
	case irCall:
		for k := uint16(0); k < nd.arg1; k++ {
			f.extraArgs[nd.arg0+k] = fn(f.extraArgs[nd.arg0+k])
		}
	case irCallIndirect:
		nd.arg2 = fn(nd.arg2)
		for k := uint16(0); k < nd.arg1; k++ {
			f.extraArgs[nd.arg0+k] = fn(f.extraArgs[nd.arg0+k])
		}
	case irSelect, irMemCopy, irMemFill, irMemScanI32, irMemVecAddI32:
		nd.arg0 = fn(nd.arg0)
		nd.arg1 = fn(nd.arg1)
		nd.arg2 = fn(nd.arg2)
	case irParam, irConstI32, irConstI64, irConstF32, irConstF64, irGlobalGet, irMemSize, irHostConstBase, irReloadGap, irUnreachable, irNop, irPhi:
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
		irI64Clz, irI64Ctz, irI64Popcnt,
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
		irF64PromoteF32, irI32ReinterpretF32, irI64ReinterpretF64, irF32ReinterpretI32, irF64ReinterpretI64:
		nd.arg0 = fn(nd.arg0)
	default:
		nd.arg0 = fn(nd.arg0)
		if nd.arg1 != railIRNoVal {
			nd.arg1 = fn(nd.arg1)
		}
	}
}
