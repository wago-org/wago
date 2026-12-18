// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"sync/atomic"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

// The operand stack and its element model — ported from WARP's Stack /
// StackElement / StackType / VariableStorage (warp/src/core/compiler/common/).
//
// The stack is the compiler's working state: a list of not-yet-emitted operands
// and deferred operations ("valent blocks"). The schedule links and deferred
// tree edges use stable arena IDs. Moving through the schedule leaves the
// records in place, including when the arena grows.
//
// A binary op like `i32.add` pushes a deferred-action node ON TOP of its two
// operand sub-trees; the operands stay on the stack and become the node's
// children (wired via parent/sibling). So a whole expression sits on the stack in
// postfix order with its root (the action node) on top, emitting no machine code
// until a "sink" forces it to condense.
//
// The operand store and its peephole transformations do not emit machine
// code. The emitter lowers the resulting values and deferred operations.

// machineType is the lowered value type (WARP's MachineType).
type machineType uint8

const (
	mtNone machineType = iota
	mtI32
	mtI64
	mtF32
	mtF64
	mtV128
	mtCustom
)

// storageKind is where a variable's value currently lives (WARP's VariableStorage
// location discriminant).
type storageKind uint8

const (
	stInvalid   storageKind = iota
	stConst                 // an immediate; cval holds the value/bits
	stFuncRef               // exact staged local ref.func provenance; aux = function index
	stReg                   // a physical register the value OWNS; reg holds it
	stSlot                  // a frame stack slot; aux holds the SP-relative slot index
	stFPSpill               // a GP value spilled into an unused FP register; reg holds V reg
	stLocalRef              // a frame-resident local read (lazy); aux = local index
	stLocalReg              // a register-pinned local read (borrowed); reg = pinned reg, aux = local
	stGlobalRef             // a reference to a wasm global; aux = global index
	stGlobReg               // a value-pinned global read (borrowed); reg = pinned reg, aux = global
	stMemRef                // a bounds-checked but not-yet-loaded memory value (deferred load):
	//	reg = effective-address register, aux = static disp
)

func fmemRefStorage(ea Reg, disp int32, f64 bool, borrow, aliasLocal int) storage {
	typ := mtF32
	size := 4
	if f64 {
		typ = mtF64
		size = 8
	}
	if aliasLocal >= 0 {
		size |= (aliasLocal + 1) << 10
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(size))}
}

// storage is the pointer-free payload of an operand tape record. Ordinary
// values use cval for constant bits and aux for a local, global, function or
// spill-slot index. Memory references use cval for address flags and borrowed
// local ownership and aux for the displacement. Custom values use cval for a
// one-based sidecar index while keeping aux available for the spill slot.
type storage struct {
	cval int64
	aux  uint32
	kind storageKind
	typ  machineType
	reg  Reg
	meta uint8 // semantic value facts and root-state bits
}

// elemCold contains state used only by custom plugin values. Keeping it out of
// storage removes a pointer and slice header from every ordinary operand node.
type elemCold struct {
	custom *coreplugins.CustomType
	vregs  []Reg
}

// elemKind tags a stack node.
type elemKind uint8

const (
	ekValue    elemKind = iota // a concrete value (const / reg / slot / local-or-global ref) — storage is live
	ekDeferred                 // an un-emitted operation with operand children
	ekBlock                    // structural control frame (block/loop/if)
	ekSkip                     // tombstone: condensed-away node, skipped in traversal
)

// elem is one node on the operand stack: a value, a deferred operation, or a
// control-frame marker. Deferred nodes carry their opcode and operand links.
type elem struct {
	// st is the variant payload. Concrete values use it as storage. Deferred
	// nodes reuse cval for two child IDs and aux for opcode plus tree depth;
	// those fields are otherwise dead for the variant. typ and the low metadata
	// bits retain their ordinary value meaning in both variants.
	st storage

	// Intrusive doubly-linked list (physical stack order).
	prev, next nodeID
}

const (
	elemKindShift = 6
	elemKindMask  = uint8(0x3 << elemKindShift)
	// Deferred nodes use the high byte of aux for their own source effects.
	// Child effects remain on their own nodes in physical Wasm order.
	deferredMayTrap     = uint32(1 << 24)
	deferredUnknown     = uint32(1 << 25)
	deferredEffectsMask = deferredMayTrap | deferredUnknown
)

func (e *elem) setDeferredOp(op wOp) {
	e.st.aux = e.st.aux&^0xff | uint32(op)
	if e.isDeferred() {
		e.st.aux = e.st.aux&^deferredEffectsMask | deferredEffectBits(op)
	}
}

func (e *elem) setDeferredDepth(depth int16) {
	e.st.aux = e.st.aux&0xff000000 | uint32(e.deferredOp()) | uint32(uint16(depth))<<8
}

type nodeID = shared.OperandID

const (
	nilNodeID      nodeID = 0
	sentinelNodeID        = shared.FirstOperandID
)

// maxDeferDepth caps deferred-tree height. condense() pins up to one register per
// level, so an unbounded left-spine (e.g. a long chain of variable shifts or
// adds) exhausts the register file. When a new node would exceed this, the deeper
// operand is condensed now, breaking the chain into register-sized segments. Set
// well under the neutral-register count so the segment always fits in one pass.
const maxDeferDepth = 6

const (
	defaultPendingNodes = 32
	maxPendingNodes     = 64
)

// stack is the operand stack: a sentinel-terminated doubly-linked list with a
// bump arena of elems (never freed mid-function; that matches single-pass usage
// and keeps temporary *elem views stable). Sub-default hints fill to a
// power-of-two total before doubling.
// At or above 256, growth fills to the next legacy cumulative boundary before
// resuming geometric chunks, so an underestimate cannot regress legacy retention.
type stack struct {
	first            []elem
	sidecar          *stackSidecar
	head             *elem
	freeHead         nodeID
	cur              uint16
	nextChunkCap     uint16
	nextGeometricCap uint16
	pendingDeferred  uint8
	maxPending       uint8
	rewindPending    bool
}

// stackSidecar holds overflow chunks, mapped arena ownership, and plugin values.
type stackSidecar struct {
	overflow [][]elem
	arena    *operandArena
	cold     []elemCold
}

const (
	defaultStackArenaCap = 256
	minStackArenaCap     = 16
	maxStackChunkCap     = 8192
)

type initialStackChunk [defaultStackArenaCap]elem

// One pointer-free chunk bounds idle retention independently of module size and
// compiler concurrency. Every slot is cleared by alloc before its next use.
var idleInitialStackChunk atomic.Pointer[initialStackChunk]

func newStack() *stack { return newStackWithCap(defaultStackArenaCap) }

func newStackWithCap(capHint int) *stack {
	s := &stack{}
	s.initWithCap(capHint)
	return s
}

// initWithCap initializes an empty stack without replacing its address. The
// function compiler may already hold an alias when fallback first needs it.
func (s *stack) initWithCap(capHint int) {
	s.initWithArena(capHint, nil)
}

func (s *stack) setElemCold(e *elem, custom *coreplugins.CustomType, vregs []Reg) {
	if e.st.cval == 0 {
		if s.sidecar == nil {
			s.sidecar = &stackSidecar{}
		}
		s.sidecar.cold = append(s.sidecar.cold, elemCold{})
		e.st.cval = int64(len(s.sidecar.cold))
	}
	*s.elemCold(e) = elemCold{custom: custom, vregs: vregs}
}

// finishFunction releases the suffix above the fixed worker-retention budget.
// The caller invokes it only after the function is complete and has severed
// scratch-owned node references. Keeping every chunk within the byte budget
// makes reuse independent of function ordering; giant overflow is ephemeral.
func (s *stack) finishFunction() (discarded uint64) {
	return s.finishFunctionWithLimit(shared.MaxRetainedStackArenaBytes)
}

func (s *stack) finishFunctionWithLimit(limit uint64) (discarded uint64) {
	elemBytes := uint64(unsafe.Sizeof(elem{}))
	retained, keep := uint64(0), 0
	count := s.chunkCount()
	for i := 0; i < count; i++ {
		chunkBytes := uint64(cap(*s.chunk(i))) * elemBytes
		if i != 0 && (retained >= limit || chunkBytes > limit-retained) {
			break
		}
		retained += chunkBytes
		keep = i + 1
	}
	if keep == count {
		return 0
	}
	for i := 0; i < keep; i++ {
		chunk := *s.chunk(i)
		clear(chunk[:cap(chunk)])
	}
	for i := keep - 1; i < len(s.sidecar.overflow); i++ {
		discarded += uint64(cap(s.sidecar.overflow[i])) * elemBytes
		s.sidecar.overflow[i] = nil
	}
	s.sidecar.overflow = s.sidecar.overflow[:keep-1]
	if arena := s.mappedArena(); arena != nil {
		end := 0
		for i := 0; i < keep; i++ {
			chunk := *s.chunk(i)
			end = max(end, shared.OperandChunkMappingEnd(arena.mapping, chunk[:cap(chunk)]))
		}
		arena.used = end
	}
	s.resetGrowthCaps()
	s.initSentinel()
	return discarded
}

func (s *stack) resetGrowthCaps() {
	next, geometric := stackArenaGrowthCaps(cap(s.first))
	s.nextChunkCap, s.nextGeometricCap = uint16(next), uint16(geometric)
	for i, count := 1, s.chunkCount(); i < count; i++ {
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
	}
}

func (s *stack) overflowID(address uintptr) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	for i := int(s.cur); i > 0; i-- {
		chunk := s.sidecar.overflow[i-1]
		offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(chunk)))
		if offset < uintptr(len(chunk))*nodeBytes {
			return shared.NewOperandID(i, int(offset/nodeBytes))
		}
	}
	panic("arm64: register owner outside the operand tape")
}

func (s *stack) oldestDeferredRoot() *elem {
	var oldest *elem
	for root := s.back(); root != nil; {
		if root.isDeferred() {
			oldest = root
		}
		root = s.prev(s.baseOfValentBlock(root))
		if root == s.head {
			break
		}
	}
	return oldest
}

// --- deferred-tree navigation (WARP: getFirstOperand / findBaseOfValentBlock) ---

// discardSimple erases a left operand whose value is no longer needed (x*0,
// x&0) — only for simple, resource-light elems: a deferred tree or a pending
// memRef keeps its node (the simplification is skipped) rather than growing a
// full recursive release path for a rare case.
func (f *fn) discardSimple(left *elem) bool {
	if left.elemKind() != ekValue {
		return false
	}
	switch left.st.kind {
	case stConst, stLocalRef, stLocalReg, stGlobReg, stSlot:
		f.erase(left)
		return true
	case stReg:
		f.release(left.st.reg)
		f.erase(left)
		return true
	}
	return false
}
