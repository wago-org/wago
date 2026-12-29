// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	a64 "github.com/wago-org/wago/src/core/encoder/arm64"
	"math/bits"
	"unsafe"
)

func lowerFunctionResultTypes(sc *scratch, vals []wasm.ValType) []machineType {
	var types []machineType
	if len(vals) <= len(sc.functionResultTypeArena) {
		types = sc.functionResultTypeArena[:len(vals)]
	} else {
		types = make([]machineType, len(vals))
	}
	for i, val := range vals {
		types[i] = mtOf(val)
	}
	return types
}

func buildModuleTypeCache(m *wasm.Module, bodyBytes int) moduleTypeCache {
	if bodyBytes < minParallelHintBodyBytes {
		return moduleTypeCache{}
	}
	memories, globals := m.MemCount(), m.GlobalCount()
	bytes := uint64(memories)*uint64(unsafe.Sizeof(wasm.MemType{})) +
		uint64(globals)*uint64(unsafe.Sizeof(wasm.GlobalType{}))
	if bytes > maxModuleTypeCacheBytes {
		return moduleTypeCache{}
	}
	c := moduleTypeCache{valid: true, funcsContiguous: true}
	if memories != 0 {
		c.memories = make([]wasm.MemType, memories)
	}
	if globals != 0 {
		c.globals = make([]wasm.GlobalType, globals)
	}
	memAt, globalAt := 0, 0
	// Fill each index space in declaration order in one pass over imports.
	for i := range m.Imports {
		typ := m.Imports[i].Type
		switch typ.Kind {
		case wasm.ExternFunc:
			if c.funcCount == 0 {
				c.funcStart = i
			} else if i != c.funcStart+c.funcCount {
				c.funcsContiguous = false
			}
			c.funcCount++
		case wasm.ExternMem:
			c.memories[memAt] = typ.MemType()
			memAt++
		case wasm.ExternGlobal:
			c.globals[globalAt] = typ.GlobalType()
			globalAt++
		}
	}
	copy(c.memories[memAt:], m.Memories)
	for i := range m.Globals {
		c.globals[globalAt+i] = m.Globals[i].Type
	}
	return c
}

func (f *zT1Fn) memoryType(index uint32) (wasm.MemType, bool) {
	if f.sc != nil && f.sc.moduleTypes.valid {
		if int(index) >= len(f.sc.moduleTypes.memories) {
			return wasm.MemType{}, false
		}
		return f.sc.moduleTypes.memories[index], true
	}
	return f.m.MemoryType(index)
}

func (f *zT1Fn) importedFunctionCount() int {
	if f.sc != nil && f.sc.moduleTypes.valid {
		return f.sc.moduleTypes.funcCount
	}
	return f.m.ImportedFuncCount()
}

// aluOps is the set of straight two-operand integer ALU ops selectInstr can fold
// operands for. commutativity is per-op.
func (o wOp) commutative() bool {
	switch o {
	case opAdd, opAnd, opOr, opXor, opMul, opEq, opNe:
		return true
	}
	return false
}

func isBinALU(o wOp) bool {
	switch o {
	case opAdd, opSub, opAnd, opOr, opXor, opMul:
		return true
	}
	return false
}

func isShift(o wOp) bool {
	switch o {
	case opShl, opShrU, opShrS, opRotl, opRotr:
		return true
	}
	return false
}

func isCompare(o wOp) bool {
	switch o {
	case opEq, opNe, opLtS, opLtU, opGtS, opGtU, opLeS, opLeU, opGeS, opGeU:
		return true
	}
	return false
}

func isUnary(o wOp) bool {
	switch o {
	case opClz, opCtz, opPopcnt:
		return true
	}
	return false
}

func isConvert(o wOp) bool {
	switch o {
	case opWrap, opSExt32, opZExt32:
		return true
	case opSExt8, opSExt16:
		return buildfeatures.SignExtensionOps != 0
	}
	return false
}

func isDivRem(o wOp) bool {
	switch o {
	case opDivU, opDivS, opRemU, opRemS:
		return true
	}
	return false
}

// shiftDigit maps a shift/rotate op to its arm64 shift-instruction kind. Named to
// mirror the amd64 backend's shiftDigit (which returned the x86 ModRM /digit);
// here it returns the orthogonal arm64 shift selector the emit path lowers with
// LSLV/LSRV/ASRV/RORV. The rotl→RORV(width-count) and const-count→immediate-form
// fixups live in condenseShift, exactly as the amd64 twin kept encoding choices
// out of this pure classifier.
func shiftDigit(o wOp) shiftKind {
	switch o {
	case opShl:
		return shLSL // logical shift left
	case opShrU:
		return shLSR // logical shift right
	case opShrS:
		return shASR // arithmetic shift right
	case opRotl:
		return shROL // rotate left (RORV over width-count)
	case opRotr:
		return shROR // rotate right (RORV)
	}
	panic("arm64: not a shift op")
}

// condOf maps a compare op to its arm64 condition code. The condXX names are the
// package-local aliases for the a64 condition set (declared in cc.go), so this
// ports verbatim from the amd64 twin — only the underlying encodings changed.
func condOf(o wOp) Cond {
	switch o {
	case opEq:
		return condE
	case opNe:
		return condNE
	case opLtS:
		return condL
	case opLtU:
		return condB
	case opGtS:
		return condG
	case opGtU:
		return condA
	case opLeS:
		return condLE
	case opLeU:
		return condBE
	case opGeS:
		return condGE
	case opGeU:
		return condAE
	}
	panic("arm64: not a compare op")
}

func isFloatCompare(op wOp) bool { return op >= opFEq && op <= opFGe }

// Emit the common empty and single-move cases before constructing callbacks.
// The resolver can keep its full window for cycles and longer sequences.
func (f *zT1Fn) emitGPParallelMoves(moves []regMove) int {
	if len(moves) <= 1 {
		if len(moves) == 1 && moves[0].dst != moves[0].src {
			f.a.MovReg64(moves[0].dst, moves[0].src)
		}
		return 0
	}
	return f.emitGPParallelMoveWindow(moves)
}

func maskOf(regs ...Reg) regMask {
	var m regMask
	for _, r := range regs {
		m |= 1 << uint(r)
	}
	return m
}

func (m regMask) has(r Reg) bool { return m&(1<<uint(r)) != 0 }

func (m regMask) add(r Reg) regMask {
	return m | 1<<uint(r)
}

func (m regMask) remove(r Reg) regMask { return m &^ (1 << uint(r)) }

func (m regMask) union(o regMask) regMask {
	return m | o
}

func (f *zT1Fn) globalType(index uint32) (wasm.GlobalType, bool) {
	if f.sc != nil && f.sc.moduleTypes.valid {
		if int(index) >= len(f.sc.moduleTypes.globals) {
			return wasm.GlobalType{}, false
		}
		return f.sc.moduleTypes.globals[index], true
	}
	return f.m.GlobalTypeByIndex(index)
}

func (f *zT1Fn) functionSignature(index uint32) (*wasm.CompType, bool) {
	if f.sc != nil && f.sc.moduleTypes.valid {
		c := &f.sc.moduleTypes
		if uint64(index) >= uint64(c.funcCount) {
			return f.m.LocalFuncType(int(uint64(index) - uint64(c.funcCount)))
		}
		if c.funcsContiguous {
			return f.m.ImportFuncType(c.funcStart + int(index))
		}
	}
	return f.m.FuncSignature(index)
}

func (w *machineWindow) append(op machineOp) {
	if int(w.n) == len(w.ops) {
		w.flush()
	}
	w.ops[w.n] = op
	w.n++
}

func (w *machineWindow) flush() {
	for i := uint8(0); i < w.n; {
		op := w.ops[i]
		if w.swapChain != nil && i+1 < w.n {
			next := w.ops[i+1]
			if op.kind == machineSwap && next.kind == machineSwap && op.src == next.dst && op.dst != next.src {
				w.swapChain(op.dst, op.src, next.src)
				w.rewrites++
				i += 2
				continue
			}
		}
		if op.kind == machineSwap {
			w.swap(op.dst, op.src)
		} else {
			w.move(op.dst, op.src)
		}
		i++
	}
	w.n = 0
}

func (f *zT1Fn) emitGPParallelMoveWindow(moves []regMove) int {
	return resolveRegMovesWindow(moves,
		func(dst, src Reg) { f.a.MovReg64(dst, src) },
		func(x, y Reg) {
			f.a.MovReg64(X16, x)
			f.a.MovReg64(x, y)
			f.a.MovReg64(y, X16)
		},
		func(a, b, c Reg) {
			f.a.MovReg64(X16, a)
			f.a.MovReg64(a, b)
			f.a.MovReg64(b, c)
			f.a.MovReg64(c, X16)
		})
}

func resolveRegMovesWindow(moves []regMove, emitMove func(dst, src Reg), emitSwap func(a, b Reg), emitSwapChain func(a, b, c Reg)) int {

	// No adjacent swap chain is possible with fewer than three requests. Avoid
	// building and flushing a symbolic window for the common empty/single moves.
	switch len(moves) {
	case 0:
		return 0
	case 1:
		if m := moves[0]; m.dst != m.src {
			emitMove(m.dst, m.src)
		}
		return 0
	case 2:
		resolveRegMoves(moves, emitMove, emitSwap)
		return 0
	}

	w := machineWindow{move: emitMove, swap: emitSwap, swapChain: emitSwapChain}
	resolveRegMoves(moves,
		func(dst, src Reg) { w.append(machineOp{kind: machineMove, dst: dst, src: src}) },
		func(a, b Reg) { w.append(machineOp{kind: machineSwap, dst: a, src: b}) })
	w.flush()
	return w.rewrites
}

// resolveRegMoves emits the moves in a safe order via emitMove (dst = src) and
// emitSwap (exchange). The move set must be a function from dst to src (each
// register written at most once), which holds for ABI argument placement.
//
// The pending graph is held as a fixed src[dst] array plus a `pending` bitmask.
// Besides avoiding a hot-path map allocation, walking destinations by increasing
// register number keeps emitted code independent of Go map iteration order and
// therefore identical between serial and parallel function compilation.
func resolveRegMoves(moves []regMove, emitMove func(dst, src Reg), emitSwap func(a, b Reg)) {
	shared.ResolveRegMoves(len(moves), func(i int) (Reg, Reg) { return moves[i].dst, moves[i].src }, emitMove, emitSwap)
}

// Reg and the register constants are reused from the arm64 encoder package so
// this backend can drive a64.Asm directly.
type Reg = a64.Reg

// Cond is the arm64 condition code, reused for compare/cset lowering.
type Cond = a64.Cond

// AArch64 condition codes, named after the amd64 backend's condXX constants so
// the compare/branch code is a mechanical rename. AArch64 has no parity flag, so
// condP/condNP are intentionally absent — the float compare path lowers unordered
// cases via FCMP's defined NZCV result (see fp.go), not a parity sequence.
const (
	condE  = a64.CondEQ // ==
	condNE = a64.CondNE // !=
	condB  = a64.CondCC // unsigned <  (LO)
	condAE = a64.CondCS // unsigned >= (HS)
	condBE = a64.CondLS // unsigned <=
	condA  = a64.CondHI // unsigned >
	condL  = a64.CondLT // signed <
	condGE = a64.CondGE // signed >=
	condLE = a64.CondLE // signed <=
	condG  = a64.CondGT // signed >
	condS  = a64.CondMI // negative (sign)
)

const (
	X0        = a64.X0
	X1        = a64.X1
	X2        = a64.X2
	X3        = a64.X3
	X4        = a64.X4
	X5        = a64.X5
	X6        = a64.X6
	X7        = a64.X7
	X8        = a64.X8
	X9        = a64.X9
	X10       = a64.X10
	X11       = a64.X11
	X12       = a64.X12
	X13       = a64.X13
	X14       = a64.X14
	X15       = a64.X15
	X16       = a64.X16
	X17       = a64.X17
	X18       = a64.X18
	X19       = a64.X19
	X20       = a64.X20
	X21       = a64.X21
	X22       = a64.X22
	X23       = a64.X23
	X24       = a64.X24
	X25       = a64.X25
	X26       = a64.X26
	X27       = a64.X27
	X28       = a64.X28
	linMemReg = X26
	FP        = a64.FP // X29, frame pointer
	LR        = a64.LR // X30, link register
	SP        = a64.SP // 31 in add/sub-imm and load/store base position
	ZR        = a64.ZR // 31, zero register in most encodings
)

// Register roles, mirroring WARP's WasmABI::REGS (aarch64_cc.hpp) but adapted to
// wago's runtime. wago's enterNative passes linMem in X1 (the wrapper-ABI arg);
// the function prologue moves it into linMemReg and keeps it there for the whole
// function. WARP uses X28 for this role, but Go uses X28 as the arm64 g register;
// keeping g intact while native code runs avoids async-preemption/signal crashes.
// X26 is AAPCS64 callee-saved and enterNative saves/restores it, so the runtime
// boundary is unaffected.

// gpAlloc is the general-purpose register allocation pool, in priority order.
// Mirrors WARP's `gpr` array (aarch64_cc.hpp):
//   - The caller-saved temporaries (X9-X15, then the remaining arg regs) come
//     first: they are the preferred homes for short-lived values, and they are
//     spilled around calls like any other operand register.
//   - The callee-saved block (X19-X27) follows: these are the pinned-local /
//     module-global / memSize candidates, carved out per module via f.reserved
//     (exactly as amd64 keeps R15/R12-R14 in gpAlloc and removes them dynamically).
//   - X1/X0 (the AAPCS64 arg/result registers) come last, so general values avoid
//     the result register until forced.
//
// Permanently excluded (never allocatable): linMemReg/X26 (linMem), X16/X17
// (backend scratch, IP0/IP1), X18 (platform), X28 (Go g), X29/FP, X30/LR, 31
// (SP/ZR).
//
// The last numScratchGP entries are the reserved scratch registers. Unlike x86,
// AArch64 has no fixed-register ALU ops (mul/div/shift are all orthogonal), so the
// reserved tail exists only to keep the result register free; it is allocated last
// for general values.
var gpAlloc = []Reg{
	// freely allocatable, caller-saved temporaries (preferred for short-lived ops)
	X9, X10, X11, X12, X13, X14, X15, X8, X7, X6, X5, X4, X3, X2,
	// callee-saved: pinned-local / module-global / memSize candidates
	X19, X20, X21, X22, X23, X24, X25, X27,
	// reserved scratch / result, allocated last (mirrors amd64 RAX/RDX/RCX/R8)
	X1, X0,
}

// numScratchGP is how many trailing gpAlloc entries are reserved scratch, matching
// WARP's resScratchRegsGPR. These are preferred last for holding locals/values.
// On arm64 there are no fixed-register instructions, so this shrinks to 2 (X1, X0)
// versus amd64's 4 — the tail only reserves the result register.
const numScratchGP = 2

// pinnedLocalRegs are callee-saved registers dedicated to hot integer locals
// (WARP recoverLocalToReg). enterNative preserves them across the Go boundary;
// wasm callees clobber them, so callers spill/reload pinned locals around calls.
// linMemReg is excluded (linMem); X24/X25 and X27 are also callee-saved but
// reserved for the linMem-size / module-global roles, so the base pin pool uses
// X19-X23.
var pinnedLocalRegs = []Reg{X19, X20, X21, X22, X23}

// pinnedFLocalRegs are V registers dedicated to hot float locals. V8-V15 are the
// AAPCS64 callee-saved FP range (only the low 64 bits are preserved), so like the
// GP pinned locals the trampoline saves/restores them across the Go boundary.
// V8-V14 form the conservative base pool, V16+ may be promoted adaptively, and
// V15 remains mergeFReg for single-result float control-flow joins.
const basePinnedFLocalRegs = 7
const callFreePinnedFLocalRegs = 17

var pinnedFLocalRegs = []Reg{
	8, 9, 10, 11, 12, 13, 14,
	// Descending V31..V16 keeps calling functions' caller-saved FP pins disjoint
	// from leaf callees (which allocate V0..V7 and V16..V23 ascending), maximizing
	// register survival across Wave-0 leaf calls with zero spills or reloads.
	31, 30, 29, 28, 27, 26, 25, 24,
	23, 22, 21, 20, 19, 18, 17, 16,
	7, 6, 5, 4,
}

// fpAllocRegs is the transient FP/SIMD operand pool. Prefer caller-saved
// V0-V7 and V16-V31 before callee-saved V8-V14 and merge register V15.
var fpAllocRegs = []Reg{
	0, 1, 2, 3, 4, 5, 6, 7,
	16, 17, 18, 19, 20, 21, 22, 23,
	24, 25, 26, 27, 28, 29, 30, 31,
	8, 9, 10, 11, 12, 13, 14, 15,
}

// isScratchGP reports whether r is one of the reserved scratch GPRs (the trailing
// numScratchGP of gpAlloc).
func isScratchGP(r Reg) bool {
	for _, s := range gpAlloc[len(gpAlloc)-numScratchGP:] {
		if s == r {
			return true
		}
	}
	return false
}

// gpAllocPos returns r's index in gpAlloc, or -1 if r is not allocatable
// (linMemReg, X16/X17, X18, X28, FP, LR, SP). Lower index = higher allocation
// priority.
func gpAllocPos(r Reg) int {
	for i, a := range gpAlloc {
		if a == r {
			return i
		}
	}
	return -1
}

// Optional compilation scratch must not grow without a fixed byte budget.
const maxModuleTypeCacheBytes = 1 << 20

// moduleTypeCache avoids repeatedly walking imports to resolve indexed memories
// and globals while compiling large modules. Tiny modules keep direct lookups so
// the cache never adds allocations to their fast path.
type moduleTypeCache struct {
	funcCount       int
	funcStart       int
	memories        []wasm.MemType
	globals         []wasm.GlobalType
	funcsContiguous bool
	valid           bool
}

// wOp is the operation a deferred-action node performs — the backend's internal
// opcode, lowered from a wasm opcode by the driver. Ported from the operation
// taxonomy WARP threads through emitDeferredAction (warp aarch64 backend); kept
// as a flat Go enum. Extended per phase; Phase 0 needs only the basic ALU ops,
// with the rest reserved for later phases.
type wOp uint8

const (
	opNone wOp = iota

	// Integer binary ALU (commutativity/encoding handled by selectInstr).
	opAdd
	opSub
	opAnd
	opOr
	opXor
	opShl
	opShrU
	opShrS
	opRotl
	opRotr
	opMul
	opDivU
	opDivS
	opRemU
	opRemS

	// Integer unary.
	opClz
	opCtz
	opPopcnt

	// Integer width conversions (unary).
	opWrap   // i32 <- i64 (truncate low 32, zero upper)
	opSExt32 // i64 <- i32 sign-extend (sxtw); also i64.extend32_s
	opZExt32 // i64 <- i32 zero-extend
	opSExt8  // sign-extend low 8  (width from typ)
	opSExt16 // sign-extend low 16 (width from typ)

	// Comparisons (produce a flag/bool).
	opEq
	opNe
	opLtS
	opLtU
	opGtS
	opGtU
	opLeS
	opLeU
	opGeS
	opGeU
	opEqz

	// Scalar floating comparisons retain float operands and produce an i32.
	opFEq
	opFNe
	opFLt
	opFGt
	opFLe
	opFGe
)

// Operation categories: each deferred op is condensed by one of the emit paths
// (binary-ALU, shift, compare, unary, div/rem), dispatched from condense().

// shiftKind enumerates the arm64 variable/immediate shift-and-rotate lowerings a
// shift op condenses to. AArch64 has no x86-style ModRM /digit selecting a shift
// variant inside one instruction; instead each op maps to an orthogonal
// instruction (LSLV/LSRV/ASRV for the shifts, RORV for the rotates). This
// replaces the amd64 backend's `/digit` selector (which returned the shl/shr/sar/
// rol/ror ModRM extension). rotl has no direct arm64 op and is realized by the
// shift emit path as RORV over the negated (width-complemented) count — see
// condenseShift — so it maps to the same rotate kind and the emit path handles
// the count fixup.
type shiftKind uint8

const (
	shLSL shiftKind = iota // logical shift left  (LSLV / LSL #imm)
	shLSR                  // logical shift right (LSRV / LSR #imm)
	shASR                  // arithmetic shift right (ASRV / ASR #imm)
	shROL                  // rotate left  (RORV over width-count; no direct op)
	shROR                  // rotate right (RORV / ROR #imm)
)

// Parallel register-move resolution (WARP's RegisterCopyResolver): placing N
// values, each already live in some register, into their target registers is a
// *parallel* move — a target may still hold a value another move needs — and the
// dependency graph can contain cycles. resolveRegMoves orders the copies so no
// move overwrites a still-needed source, breaking pure cycles with a swap. Used
// to marshal call arguments into the register-ABI argument registers.

// regMove requests dst = src. dst == src is a no-op.
type regMove struct{ dst, src Reg }

const maxMachineWindow = 24

type machineOpKind uint8

const (
	machineMove machineOpKind = iota
	machineSwap
)

type machineOp struct {
	kind     machineOpKind
	dst, src Reg
}

// machineWindow is the first fixed-capacity symbolic machine-operation seam.
// It currently covers resolved ABI/entry register shuffles, whose end is an
// explicit call or body boundary. Capacity exhaustion flushes in program order;
// no correctness or compile work depends on retaining the whole shuffle.
type machineWindow struct {
	ops       [maxMachineWindow]machineOp
	n         uint8
	move      func(dst, src Reg)
	swap      func(a, b Reg)
	swapChain func(a, b, c Reg)
	rewrites  int
}

// regMask is a bitset of physical registers, one bit per register (GPRs occupy
// bits 0..30; V (SIMD/FP) registers, when added later, occupy bits 32..63). It
// backs the allocator's occupancy/protection sets. Ported from WARP's RegMask
// (uint64 bitset with add/unmask/contains/all/none/count).
type regMask uint64

func (m regMask) count() int { return bits.OnesCount64(uint64(m)) }

// firstIn returns the first register from order that is present in m, or ok=false.
func (m regMask) firstIn(order []Reg) (Reg, bool) {
	for _, r := range order {
		if m.has(r) {
			return r, true
		}
	}
	return 0, false
}
