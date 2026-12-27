// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

import (
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	coreplugins "github.com/wago-org/wago/src/core/plugins"
)

// Disable for paired code-generation and performance comparisons.
var repeatedLocalEarly = true

func (s *stack) treeUsesBorrowedLocal(e *elem, kind storageKind, idx uint32) bool {
	if e == nil {
		return false
	}
	if e.isValue() {
		return e.st.kind == kind && e.st.aux == idx
	}
	return e.isDeferred() && (s.treeUsesBorrowedLocal(s.child0(e), kind, idx) || s.treeUsesBorrowedLocal(s.child1(e), kind, idx))
}

// Look only at a short portion of the pending stack. Another deferred root can
// compete with this tree for registers; constants and already-placed values do
// not justify materializing this expression early on their own.
func (f *fn) hasNearbyDeferredRoot(node *elem) bool {
	for e, n := f.s.prev(f.s.baseOfValentBlock(node)), 0; e != f.s.head && n < 16; e, n = f.s.prev(e), n+1 {
		if e.st.hasLogicalRoot() && e.isDeferred() {
			return true
		}
	}
	return false
}

func (s *stack) nodeMemory() (used, reserved uint64) {
	for i := range s.chunks {
		reserved += uint64(cap(s.chunks[i]))
		if i <= int(s.cur) {
			used += uint64(len(s.chunks[i]))
		}
	}
	size := uint64(unsafe.Sizeof(elem{}))
	coldSize := uint64(unsafe.Sizeof(elemCold{}))
	return used*size + uint64(len(s.cold))*coldSize,
		reserved*size + uint64(cap(s.cold))*coldSize
}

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

func (t machineType) is64() bool    { return t == mtI64 || t == mtF64 }
func (t machineType) isFloat() bool { return t == mtF32 || t == mtF64 }
func (t machineType) isV128() bool  { return t == mtV128 }
func (t machineType) isXMM() bool   { return t.isFloat() || t.isV128() || t == mtCustom }
func (t machineType) stackSlots() int {
	if t == mtV128 {
		return 2
	}
	return 1
}

// storageKind is where a variable's value currently lives (WARP's VariableStorage
// location discriminant).
type storageKind uint8

const (
	stInvalid   storageKind = iota
	stConst                 // an immediate; cval holds the value/bits
	stFuncRef               // exact staged local ref.func provenance; aux = function index
	stReg                   // a physical register the value OWNS; reg holds it
	stSlot                  // a frame stack slot; aux holds the RSP-relative slot index
	stLocalRef              // a frame-resident local read (lazy); aux = local index
	stLocalReg              // a register-pinned local read (borrowed); reg = pinned reg, aux = local
	stGlobalRef             // a reference to a wasm global; aux = global index
	stGlobReg               // a value-pinned global read (borrowed); reg = pinned reg, aux = global
	stMemRef                // a bounds-checked but not-yet-loaded memory value (deferred load):
	//	reg = effective-address register, aux = static disp, cval holds flags and local ownership
)

// memRefStorage builds the storage for a deferred integer load: the bounds check
// has already run and `ea` holds the effective address, but the mov is deferred
// so it can be folded as an r/m operand into a consuming op. borrow >= 0 marks
// ea as local `borrow`'s pinned register read in place (WARP liftToRegInPlace):
// consumers must not write or release it, and a local.set of that local
// materializes the load first (realizeLocalRefs).
func memRefStorage(ea Reg, disp int32, size int, signed, wide bool, borrow int) storage {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	sidx := size
	if signed {
		sidx |= 0x100
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(sidx))}
}

func fmemRefStorage(ea Reg, disp int32, f64 bool, borrow int) storage {
	typ := mtF32
	size := 4
	if f64 {
		typ = mtF64
		size = 8
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(size))}
}

func (st storage) memDisp() int32  { return int32(st.aux) }
func (st storage) slotIndex() int  { return int(st.aux) }
func (st storage) index() int      { return int(st.aux) }
func (st storage) memSize() int    { return int(shared.MemoryOperandFlags(st.cval) & 0xff) }
func (st storage) memSigned() bool { return shared.MemoryOperandFlags(st.cval)&0x100 != 0 }

// memBorrow returns the local whose pinned register serves as this deferred
// load's address, or -1 when the address register is owned.
func (st storage) memBorrow() int { return shared.MemoryOperandBorrow(st.cval) }

// memRefFoldable reports whether a deferred load can be folded directly as an
// ALU/CMP r/m operand of the given width — only full-width loads (no sub-width
// sign/zero extension) matching the op width.
func memRefFoldable(st storage, w bool) bool {
	return (w && st.memSize() == 8) || (!w && st.memSize() == 4)
}

// storage is the pointer-free payload of a tape record. Aux holds the
// storage index, displacement, provenance marker or deferred operation labels.
// The second word of data lives in cval, whose interpretation follows the
// storage kind and machine type.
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
)

// The operand stack stores live values and deferred operations in stable chunks.
// Tape coordinates link each operand into the physical stack. Deferred trees
// occupy contiguous ranges in postfix order until they emit machine code.
//
// elem is one node on the operand stack: a value, a deferred operation, or a
// control-frame marker. Deferred nodes carry their opcode and operand links.
type elem struct {
	// st is the variant payload. Concrete values use it as storage. Deferred
	// nodes reuse aux for their opcode, depth, and register-need labels, and
	// cval for their two operand links.
	st storage

	// Intrusive doubly-linked list (physical stack order).
	prev, next nodeID
}

type nodeID = shared.OperandID

const sentinelNodeID = shared.FirstOperandID

const deferredStorageKind storageKind = 1 << 6

func (e *elem) elemKind() elemKind {
	if e.st.kind == deferredStorageKind {
		return ekDeferred
	}
	return ekValue
}
func (e *elem) setElemKind(kind elemKind) {
	if kind == ekDeferred {
		e.st.kind = deferredStorageKind
		return
	}
	e.st.kind = stInvalid
}

func (e *elem) isValue() bool { return e.st.kind != deferredStorageKind }

func (e *elem) child0ID() nodeID {
	if e.isValue() {
		return 0
	}
	left, _ := shared.UnpackOperandPair(e.st.cval)
	return left
}

func (e *elem) child1ID() nodeID {
	if e.isValue() {
		return 0
	}
	_, right := shared.UnpackOperandPair(e.st.cval)
	return right
}

func (e *elem) setChildren(left, right nodeID) {
	e.st.cval = shared.PackOperandPair(left, right)
}

func (e *elem) deferredOp() wOp { return wOp(e.st.aux) }
func (e *elem) setDeferredOp(op wOp) {
	e.st.aux = e.st.aux&^0xff | uint32(op)
}

// deferredDepth is the deferred-subtree height. registerNeed is its bounded
// Sethi-Ullman label. Both fit in a byte: depth is capped at maxDeferDepth and
// register demand cannot exceed that height plus one.
func (e *elem) deferredDepth() int16 { return int16(uint8(e.st.aux >> 8)) }
func (e *elem) setDeferredDepth(depth int16) {
	e.st.aux = e.st.aux&^0xff00 | uint32(uint8(depth))<<8
}
func (e *elem) registerNeed() int16 { return int16(uint8(e.st.aux >> 16)) }
func (e *elem) setRegisterNeed(need int16) {
	e.st.aux = e.st.aux&^0xff0000 | uint32(uint8(need))<<16
}

func (e *elem) valueType() machineType { return e.st.typ }
func (e *elem) setValueType(typ machineType) {
	e.st.typ = typ
}

// deferDepthOf is the subtree height contributed by an operand: its deferDepth
// when deferred, else 0 (a concrete value is a leaf).
func deferDepthOf(e *elem) int16 {
	if e != nil && e.isDeferred() {
		return e.deferredDepth()
	}
	return 0
}

// maxDeferDepth caps deferred-tree height. condense() pins up to one register per
// level, so an unbounded left-spine (e.g. a long chain of variable shifts or
// adds) exhausts the register file. When a new node would exceed this, the deeper
// operand is condensed now, breaking the chain into register-sized segments. Set
// well under the neutral-register count so the segment always fits in one pass.
const maxDeferDepth = 6

// isDeferred reports whether e is an un-emitted operation.
func (e *elem) isDeferred() bool { return e.st.kind == deferredStorageKind }

// stack is the operand stack: a sentinel-terminated doubly-linked list backed by
// a chunked bump arena of elems. Each chunk is a fixed-capacity []elem that is
// never reallocated once created, so every *elem handed out stays valid for the
// live range of each node even as the arena grows without bound. Growth fills to
// a power-of-two total before doubling, then extends by capped chunks. reset()
// reuses every chunk
// across the module compile up to a fixed byte ceiling, so ordinary recurring
// demand allocates once while giant-function overflow remains ephemeral. Nodes
// can be reused at proven-empty top-level reader checkpoints; other node
// pointers remain stable until the function finishes.
type stack struct {
	arena              *operandArena
	first              []elem // full capacity of chunks[0] for single-index node/id fast path
	chunks             [][]elem
	activeChunk        *[]elem // points into chunks; refreshed after header-array growth
	cold               []elemCold
	head               *elem
	cur                uint32
	logicalDepth       uint32
	canonicalSlots     bool
	hasGCRoots         bool
	nextChunkCap       uint16
	nextGeometricCap   uint16
	spillExtentValid   bool
	pendingEffects     uint8
	pendingPrefixLoads bool
	rewindPending      bool
	spillExtent        uint32
	spilledPrefix      *elem
	// Last node of a prefix checked by a full pending-effect barrier.
	pendingPrefix *elem
}

const (
	defaultStackArenaCap = 256  // first chunk capacity
	minStackArenaCap     = 16   // floor for an explicitly-sized first chunk
	maxStackChunkCap     = 8192 // ceiling on geometric chunk growth
)

func newStack() *stack { return newStackWithCap(defaultStackArenaCap) }

func newStackWithCap(capHint int) *stack {
	s := &stack{}
	s.initWithCap(capHint)
	return s
}

// initWithCap initializes an empty stack without replacing its address. The
// function compiler may already hold an alias when fallback first needs it.
func (s *stack) initWithCap(capHint int) {
	capHint = min(max(capHint, minStackArenaCap), shared.MaxOperandSlots)
	next, geometric := stackArenaGrowthCaps(capHint)
	arena := s.arena
	*s = stack{
		arena:            arena,
		chunks:           [][]elem{operandArenaChunk(arena, capHint)},
		nextChunkCap:     uint16(next),
		nextGeometricCap: uint16(geometric),
	}
	s.initSentinel()
}

func stackArenaGrowthCaps(firstCap int) (next, geometric int) {
	// Fill to the next geometric total before doubling it. Once chunks
	// reach their maximum size, extend the total by that fixed size.
	total := minStackArenaCap
	for total <= firstCap {
		total += min(total, maxStackChunkCap)
	}
	return total - firstCap, min(total, maxStackChunkCap)
}

// initSentinel rewinds to the first chunk and installs the sentinel node.
func (s *stack) initSentinel() {
	s.cur = 0
	chunk := &s.chunks[0]
	s.first = (*chunk)[:cap(*chunk)]
	s.activeChunk = chunk
	*chunk = append((*chunk)[:0], elem{})
	s.head = &(*chunk)[0]
	s.head.prev, s.head.next = sentinelNodeID, sentinelNodeID
	s.logicalDepth = 0
	s.canonicalSlots = true
	s.hasGCRoots = false
	s.pendingEffects = 0
	s.pendingPrefix, s.pendingPrefixLoads = nil, false
	s.spillExtent, s.spillExtentValid, s.spilledPrefix = 0, true, nil
	s.rewindPending = false
}

// reset rewinds the stack to empty for reuse by the next function in a module
// compile, retaining every chunk's backing array so the common case allocates
// nothing per function. The prior function's nodes are dead by the time this is
// called (its code is already emitted). Clear each used chunk once on reuse;
// the remaining capacity is already zero, so alloc need not clear every node.
func (s *stack) reset() {
	clear(s.chunks[0])
	clear(s.cold[:cap(s.cold)])
	s.cold = s.cold[:0]
	s.initSentinel()
}

func (s *stack) elemCold(e *elem) *elemCold {
	if e.st.typ != mtCustom || e.st.cval == 0 {
		return nil
	}
	return &s.cold[e.st.cval-1]
}

func (s *stack) setElemCold(e *elem, custom *coreplugins.CustomType, vregs []Reg) {
	if e.st.cval == 0 {
		s.cold = append(s.cold, elemCold{})
		e.st.cval = int64(len(s.cold))
	}
	*s.elemCold(e) = elemCold{custom: custom, vregs: vregs}
}

func (s *stack) clearElemCold(e *elem) {
	if cold := s.elemCold(e); cold != nil {
		*cold = elemCold{}
	}
}

// finishFunction releases the suffix above the fixed worker-retention budget.
// The caller invokes it only after the function is complete and has severed
// scratch-owned node references. Keeping every chunk within the byte budget
// makes reuse independent of function ordering; giant overflow is ephemeral.
func (s *stack) finishFunction() (discarded uint64) {
	elemBytes := uint64(unsafe.Sizeof(elem{}))
	retained, keep := uint64(0), 0
	for i := range s.chunks {
		chunkBytes := uint64(cap(s.chunks[i])) * elemBytes
		if i != 0 && (retained >= shared.MaxRetainedStackArenaBytes || chunkBytes > shared.MaxRetainedStackArenaBytes-retained) {
			break
		}
		retained += chunkBytes
		keep = i + 1
	}
	if keep == len(s.chunks) {
		return 0
	}
	for i := 0; i < keep; i++ {
		clear(s.chunks[i][:cap(s.chunks[i])])
	}
	for i := keep; i < len(s.chunks); i++ {
		discarded += uint64(cap(s.chunks[i])) * elemBytes
		s.chunks[i] = nil
	}
	s.chunks = s.chunks[:keep]
	s.resetGrowthCaps()
	s.initSentinel()
	return discarded
}

func (s *stack) resetGrowthCaps() {
	next, geometric := stackArenaGrowthCaps(cap(s.chunks[0]))
	s.nextChunkCap, s.nextGeometricCap = uint16(next), uint16(geometric)
	for range s.chunks[1:] {
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
	}
}

func stackArenaCapForBody(bodyLen, nLocals int) int {
	// Most node-producing opcodes are one byte, while locals, constants, calls,
	// memory operations, and prefixed instructions also carry immediates. One
	// node per two body bytes is a cheap corpus-backed estimate that avoids the
	// former per-opcode predictor. Stable chunk growth preserves correctness when
	// an unusually dense function exceeds it.
	nodes := bodyLen / 2
	return nodes + nLocals/4 + 1
}

// alloc returns a fresh zeroed node from the arena. The returned pointer is
// stable for the life of the function: chunks are never reallocated, and when the
// current chunk is full alloc advances to (or grows) the next one rather than
// growing the current backing array in place.
func (s *stack) alloc() *elem {
	if e := s.tryAlloc(); e != nil {
		return e
	}
	return s.allocNextChunk()
}

// tryAlloc keeps ordinary allocation inlineable. A full chunk returns nil
// without changing state; callers enter allocNextChunk only on that slow path.
func (s *stack) tryAlloc() *elem {
	chunk := s.activeChunk
	n := len(*chunk)
	if n < cap(*chunk) {
		// Index the full capacity under the existing n < cap proof before
		// publishing the longer used prefix. Both operations remain checked Go.
		e := &(*chunk)[:cap(*chunk)][n]
		*chunk = (*chunk)[:n+1]
		return e
	}
	return nil
}

// Keep growth and clearing of reused chunks off the per-operand path.
//
//go:noinline
func (s *stack) allocNextChunk() *elem {
	if s.cur == shared.MaxOperandChunk {
		panic("amd64: operand tape capacity exceeded")
	}
	s.cur++
	if int(s.cur) == len(s.chunks) {
		s.chunks = append(s.chunks, operandArenaChunk(s.arena, int(s.nextChunkCap)))
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap *= 2
			if s.nextGeometricCap > maxStackChunkCap {
				s.nextGeometricCap = maxStackChunkCap
			}
		}
	} else {
		clear(s.chunks[s.cur])
	}
	chunk := &s.chunks[s.cur]
	s.activeChunk = chunk
	*chunk = (*chunk)[:1]
	return &(*chunk)[0]
}

func (s *stack) node(id nodeID) *elem {
	index := int(id - 1)
	if index < len(s.first) {
		return &s.first[index]
	}
	return s.overflowNode(id)
}

func (s *stack) overflowNode(id nodeID) *elem {
	if id == 0 {
		return nil
	}
	return &s.chunks[id.Chunk()][id.Slot()]
}

func (s *stack) id(e *elem) nodeID {
	if e == nil {
		return 0
	}
	const nodeBytes = unsafe.Sizeof(elem{})
	address := uintptr(unsafe.Pointer(e))
	if offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(s.first))); offset < uintptr(len(s.first))*nodeBytes {
		return nodeID(offset/nodeBytes + 1)
	}
	return s.overflowID(address)
}

//go:noinline
func (s *stack) overflowID(address uintptr) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	for i := 1; i <= int(s.cur); i++ {
		chunk := s.chunks[i]
		offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(chunk)))
		if offset < uintptr(len(chunk))*nodeBytes {
			return shared.NewOperandID(i, int(offset/nodeBytes))
		}
	}
	panic("amd64: node outside operand tape")
}

func (s *stack) prev(e *elem) *elem   { return s.node(e.prev) }
func (s *stack) next(e *elem) *elem   { return s.node(e.next) }
func (s *stack) child0(e *elem) *elem { return s.node(e.child0ID()) }
func (s *stack) child1(e *elem) *elem { return s.node(e.child1ID()) }

// push appends e as the new top of the stack and returns it.
func (s *stack) push(e *elem) *elem {
	return s.link(e, s.id(e))
}

// pushAllocated appends the most recently allocated tape record.
func (s *stack) pushAllocated(e *elem) *elem {
	return s.link(e, shared.NewOperandID(int(s.cur), len(*s.activeChunk)-1))
}

func (s *stack) link(e *elem, id nodeID) *elem {
	last := s.prev(s.head)
	e.prev, e.next = s.head.prev, sentinelNodeID
	last.next, s.head.prev = id, id
	return e
}

// pushValue pushes a concrete value with the given storage.
func (s *stack) pushValue(st storage) *elem {
	s.canonicalSlots = false
	if st.hasGCRoot() {
		s.hasGCRoots = true
	}
	st.setLogicalRoot(true)
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.setElemKind(ekValue)
	e.st = st
	s.noteSpill(st)
	s.recordStorageEffects(st)
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushIntegerConstant initializes a scalar literal in its zeroed arena node.
// Logical depth and canonical-slot invalidation match pushValue. Numeric
// constants cannot introduce a collector root.
func (s *stack) pushIntegerConstant(typ machineType, value int64) *elem {
	s.canonicalSlots = false
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.st.kind = stConst
	e.st.typ = typ
	e.st.cval = value
	e.st.meta = uint8(storageLogicalRoot)
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushLocalRead initializes a local.get directly in its zeroed arena node.
// Both local storage kinds carry a pending local read and cannot introduce a
// spill. The caller marks reference roots after constructing the local value.
func (s *stack) pushLocalRead(kind storageKind, typ machineType, reg Reg, index uint32) *elem {
	s.canonicalSlots = false
	e := s.tryAlloc()
	if e == nil {
		e = s.allocNextChunk()
	}
	e.st.kind = kind
	e.st.typ = typ
	e.st.reg = reg
	e.st.aux = index
	e.st.meta = uint8(storageLogicalRoot)
	s.pendingEffects |= pendingLocalRef
	s.logicalDepth++
	return s.pushAllocated(e)
}

// pushDeferred replaces one or two logical operands with their deferred
// expression node. The physical operand nodes remain linked as the expression
// tree, while the logical depth changes only by the arity reduction.
func (s *stack) pushDeferred(e *elem) *elem {
	if isDivRem(e.deferredOp()) {
		s.pendingEffects |= pendingTrap
	}
	s.canonicalSlots = false
	arity := 1
	if e.child1ID() != 0 {
		arity = 2
	}
	if e.child0ID() == 0 || int(s.logicalDepth) < arity {
		panic("amd64: deferred node has invalid logical operands")
	}
	left, right := s.child0(e), s.child1(e)
	if !left.st.hasLogicalRoot() || (right != nil && !right.st.hasLogicalRoot()) {
		panic("amd64: deferred node operands are not stack roots")
	}
	left.st.setLogicalRoot(false)
	if right != nil {
		right.st.setLogicalRoot(false)
	}
	e.st.setLogicalRoot(true)
	if arity == 2 {
		s.logicalDepth--
	}
	return s.push(e)
}

// back returns the top element, or nil when empty.
func (s *stack) back() *elem {
	if s.head.prev == sentinelNodeID {
		return nil
	}
	return s.prev(s.head)
}

// erase unlinks e from the physical list (used when a node is condensed away or
// consumed). It does not touch parent/sibling links.
func (s *stack) erase(e *elem) {
	if s.pendingPrefix == e {
		s.pendingPrefix = s.prev(e)
	}
	s.forgetSpill(e)
	s.canonicalSlots = false
	if e.st.hasLogicalRoot() {
		e.st.setLogicalRoot(false)
		if s.logicalDepth == 0 {
			panic("amd64: negative logical operand depth")
		}
		s.logicalDepth--
	}
	s.prev(e).next, s.next(e).prev = e.next, e.prev
	e.prev, e.next = 0, 0
	if s.head.next == sentinelNodeID {
		s.pendingEffects &^= pendingLocalRef
	}
}

// exposeLogicalRoot restores a deferred operand that an optimization peeled
// from a wrapper without changing the logical stack depth.
func (s *stack) exposeLogicalRoot(e *elem) {
	s.canonicalSlots = false
	if e == nil || e.st.hasLogicalRoot() {
		panic("amd64: invalid logical operand root exposure")
	}
	e.st.setLogicalRoot(true)
	s.logicalDepth++
}

// --- deferred-tree navigation (WARP: getFirstOperand / findBaseOfValentBlock) ---

// baseOfValentBlock walks the left spine of the valent block rooted at `root`
// down to its deepest leaf — the physical bottom of the block. Mirrors WARP's
// findBaseOfValentBlock.
func (s *stack) baseOfValentBlock(root *elem) *elem {
	top := root
	for top.isDeferred() {
		top = s.child0(top)
	}
	return top
}

// pushBinOp pushes a deferred binary operation over the top two valent blocks:
// the right operand is the current top block, the left is the block below it.
// Guard-mode div/rem resolves pending traps now; other ops wait for a sink.
func (f *fn) pushBinOp(op wOp, typ machineType) {
	right := f.s.back()
	left := f.s.prev(f.s.baseOfValentBlock(right))
	// Constant-fold when both operands are constants (WARP tryConstantPropagation).
	if right.isValue() && right.st.kind == stConst &&
		left.isValue() && left.st.kind == stConst {
		if foldable(op) {
			f.stats.peep("const-fold")
			v := foldBin(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			// The left operand is already the remaining logical root. Reuse it
			// instead of erasing, allocating, and republishing the same position.
			f.s.clearElemCold(left)
			f.replaceStorage(left, storage{kind: stConst, typ: typ, cval: v})
			return
		}
		if isCompare(op) {
			// typ carries the operand width; a compare's result is always i32.
			f.stats.peep("const-fold")
			v := foldCompare(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.s.clearElemCold(left)
			f.replaceStorage(left, storage{kind: stConst, typ: mtI32, cval: v})
			return
		}
	}
	// One-constant algebraic simplification + strength reduction (P4): identities
	// collapse without emitting a node; expensive ops rewrite to cheaper ones.
	if right.isValue() && right.st.kind == stConst {
		if op2, done := f.simplifyConstRHS(op, typ, left, right); done {
			f.stats.peep("alu-identity")
			return
		} else if op2 != op {
			f.stats.peep("strength-reduce")
			op = op2 // strength-reduced (mul 2ⁿ → shl, div_u 2ⁿ → shr_u, rem_u 2ⁿ → and)
		}
	}
	// Only matching local leaves can simplify. Reject other storage here so
	// deferred trees and ordinary RHS operands avoid entering the cold helper.
	if (left.st.kind == stLocalRef || left.st.kind == stLocalReg) &&
		left.st.kind == right.st.kind && left.st.aux == right.st.aux &&
		f.simplifySameOperand(op, typ, left, right) {
		f.stats.peep("same-operand")
		return
	}
	// Cap deferred-tree height: condense the deeper operand now if deferring this
	// op would push the subtree past maxDeferDepth, so the tree condense() later
	// walks never pins more registers than the file holds. Rare on real code
	// (shallow trees), essential for pathological chains.
	if deferDepthOf(left) >= maxDeferDepth {
		f.materialize(left)
	}
	if deferDepthOf(right) >= maxDeferDepth {
		f.materialize(right)
	}
	node := f.s.tryAlloc()
	if node == nil {
		node = f.s.allocNextChunk()
	}
	node.setElemKind(ekDeferred)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	node.setDeferredOp(op)
	node.setValueType(typ)
	if f.opt(optValueFacts) {
		node.st.setValueFacts(deferredResultFacts(op, typ))
	}
	node.setChildren(f.s.id(left), f.s.id(right))
	f.s.labelDeferredNode(node)
	f.s.pushDeferred(node)
	// A repeated borrowed local keeps intermediate values live until a larger
	// pending expression is eventually consumed. Under stack pressure, finish
	// this pure arithmetic tree now so the allocator can release those values.
	// Materialize earlier trapping roots first to preserve source trap order.
	if repeatedLocalEarly && (op == opAdd || op == opSub || op == opMul) && f.s.logicalDepth >= 2 && left.isDeferred() && right.isValue() &&
		(right.st.kind == stLocalReg || right.st.kind == stLocalRef) &&
		f.hasNearbyDeferredRoot(node) && f.s.treeUsesBorrowedLocal(left, right.st.kind, right.st.aux) && f.s.treeReorderSafe(node) {
		f.materializeTrapsBefore(node)
		f.materialize(node)
		f.stats.peep("repeated-local-early")
	}
	if f.guardMode && isDivRem(op) {
		// A later guard-backed load can execute when its address is evicted.
		// Emit this mandatory trap before such a load becomes a spill candidate.
		f.materializePendingTraps()
	}
}

func max16(a, b int16) int16 {
	if a > b {
		return a
	}
	return b
}

// simplifyConstRHS applies algebraic identities and strength reduction for a
// constant right operand. Returns (newOp, true) when fully handled (identity
// collapsed or constant result pushed), or (possibly rewritten op, false) when a
// deferred node should still be created. The right elem's cval may be rewritten
// (shift count / mask) alongside an op rewrite.
func (f *fn) simplifyConstRHS(op wOp, typ machineType, left, right *elem) (wOp, bool) {
	w := typ.is64()
	c := right.st.cval
	cu := uint64(c)
	ones := ^uint64(0)
	shiftMask := int64(63)
	if !w {
		cu = uint64(uint32(c))
		ones = uint64(^uint32(0))
		shiftMask = 31
	}
	dropRight := func() (wOp, bool) { f.erase(right); return op, true }
	switch op {
	case opAdd, opSub, opOr, opXor:
		if cu == 0 {
			return dropRight() // x±0, x|0, x^0 → x
		}
	case opShl, opShrU, opShrS, opRotl, opRotr:
		if c&shiftMask == 0 {
			return dropRight() // shift/rotate by 0 (mod width) → x
		}
	case opAnd:
		if cu == ones {
			return dropRight() // x & ~0 → x
		}
		if cu == 0 && f.discardSimple(left) {
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true // x & 0 → 0
		}
	case opMul:
		switch {
		case cu == 1:
			return dropRight() // x*1 → x
		case cu == 0 && f.discardSimple(left):
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true // x*0 → 0
		case cu != 0 && cu&(cu-1) == 0: // x * 2ⁿ → x << n
			right.st.cval = int64(log2u(cu))
			return opShl, false
		}
	case opDivU:
		switch {
		case cu == 1:
			return dropRight() // x/1 → x
		case cu != 0 && cu&(cu-1) == 0: // x /ᵤ 2ⁿ → x >>ᵤ n
			right.st.cval = int64(log2u(cu))
			return opShrU, false
		}
	case opRemU:
		switch {
		case cu == 1 && f.discardSimple(left): // x %ᵤ 1 → 0
			f.erase(right)
			f.pushValue(storage{kind: stConst, typ: typ})
			return op, true
		case cu != 0 && cu&(cu-1) == 0: // x %ᵤ 2ⁿ → x & (2ⁿ-1)
			right.st.cval = int64(cu - 1)
			return opAnd, false
		}
	}
	return op, false
}

// simplifySameOperand handles `local.get x; local.get x; <op>` — both operands
// reading the same local (borrowed or lazy): sub/xor → 0, and/or → x.
func (f *fn) simplifySameOperand(op wOp, typ machineType, left, right *elem) bool {
	if !left.isValue() || !right.isValue() {
		return false
	}
	sameLocal := (left.st.kind == stLocalRef || left.st.kind == stLocalReg) &&
		left.st.kind == right.st.kind && left.st.aux == right.st.aux
	if !sameLocal {
		return false
	}
	switch op {
	case opSub, opXor:
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: typ})
		return true
	case opAnd, opOr:
		f.erase(right) // x stays
		return true
	case opEq, opLeS, opLeU, opGeS, opGeU:
		// x==x, x<=x, x>=x → 1 (integer compares only; floats go through fp.go).
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: mtI32, cval: 1})
		return true
	case opNe, opLtS, opLtU, opGtS, opGtU:
		// x!=x, x<x, x>x → 0.
		f.erase(right)
		f.erase(left)
		f.pushValue(storage{kind: stConst, typ: mtI32})
		return true
	}
	return false
}

// discardSimple erases a left operand whose value is no longer needed (x*0,
// x&0) — only for simple, resource-light elems: a deferred tree or a pending
// memRef keeps its node (the simplification is skipped) rather than growing a
// full recursive release path for a rare case.
func (f *fn) discardSimple(left *elem) bool {
	if !left.isValue() {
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

func log2u(v uint64) int {
	n := 0
	for v > 1 {
		v >>= 1
		n++
	}
	return n
}

// pushUnOp pushes a deferred unary operation over the top valent block (clz/ctz/
// popcnt/eqz). typ carries the operand width; compare-style results become i32
// when condensed.
func (f *fn) pushUnOp(op wOp, typ machineType) {
	operand := f.s.back()
	// Constant-fold clz/ctz/popcnt/eqz and the width conversions over a constant.
	if operand.isValue() && operand.st.kind == stConst {
		if v, rtyp, ok := foldUnaryConst(op, operand.st.cval, typ); ok {
			f.stats.peep("const-fold")
			f.erase(operand)
			f.pushValue(storage{kind: stConst, typ: rtyp, cval: v})
			return
		}
	}
	if deferDepthOf(operand) >= maxDeferDepth {
		f.materialize(operand) // cap deferred-tree height (see pushBinOp)
	}
	node := f.s.tryAlloc()
	if node == nil {
		node = f.s.allocNextChunk()
	}
	node.setElemKind(ekDeferred)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	node.setDeferredOp(op)
	node.setValueType(typ)
	if f.opt(optValueFacts) {
		node.st.setValueFacts(deferredResultFacts(op, typ))
	}
	node.setChildren(f.s.id(operand), 0)
	f.s.labelDeferredNode(node)
	f.s.pushDeferred(node)
}

// Slot extent excludes spillFloor, which belongs to the current flush only.
func (s *stack) noteSpill(st storage) {
	if st.kind == stSlot && s.spillExtentValid {
		end := st.slotIndex() + st.typ.stackSlots()
		if uint64(end) > uint64(^uint32(0)) {
			s.spillExtentValid = false
			return
		}
		if uint32(end) > s.spillExtent {
			s.spillExtent = uint32(end)
		}
	}
}

func (s *stack) forgetSpill(e *elem) {
	if e.prev == 0 || e.next == 0 || !e.isValue() || e.st.kind != stSlot {
		return
	}
	if e.st.slotIndex()+e.st.typ.stackSlots() == int(s.spillExtent) {
		s.spillExtentValid = false
	}
	// A previously skipped slot may now become a register-resident value.
	s.spilledPrefix = nil
}

// Skip only a contiguous slot prefix, retaining the existing deepest-victim policy.
func (s *stack) firstUnspilled() *elem {
	last := s.spilledPrefix
	if last == nil {
		last = s.head
	}
	e := s.next(last)
	for e != s.head && e.isValue() && e.st.kind == stSlot {
		last, e = e, s.next(e)
	}
	s.spilledPrefix = last
	return e
}

const (
	pendingTrap uint8 = 1 << iota
	pendingLoad
	pendingLocalRef
)

// Summaries may be stale positives after a discard, never stale negatives.
func (s *stack) recordStorageEffects(st storage) {
	if st.kind == stMemRef {
		s.pendingEffects |= pendingLoad
	}
	if st.kind == stLocalRef || st.kind == stLocalReg || st.kind == stMemRef && st.memBorrow() >= 0 {
		s.pendingEffects |= pendingLocalRef
	}
}
