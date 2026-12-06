// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

func (s *stack) nodeMemory() (used, reserved uint64) {
	for i, count := 0, s.chunkCount(); i < count; i++ {
		chunk := *s.chunk(i)
		reserved += uint64(cap(chunk))
		if i <= int(s.cur) {
			used += uint64(len(chunk))
		}
	}
	size := uint64(unsafe.Sizeof(elem{}))
	coldSize := uint64(unsafe.Sizeof(elemCold{}))
	return used*size + uint64(len(s.coldValues()))*coldSize,
		reserved*size + uint64(cap(s.coldValues()))*coldSize
}

func (t machineType) is64() bool { return t == mtI64 || t == mtF64 }

func (t machineType) isFloat() bool { return t == mtF32 || t == mtF64 }

func (t machineType) isV128() bool { return t == mtV128 }

// isXMM reports whether the value lives in the SIMD/FP register file (V0–V31 on
// arm64 — the analog of x86's XMM registers). Name kept per the port contract's
// type/method-name-parity rule so the sibling emit files read like the originals.
func (t machineType) isXMM() bool { return t.isFloat() || t.isV128() || t == mtCustom }

func (t machineType) stackSlots() int {
	if t == mtV128 {
		return 2
	}
	return 1
}

// memRefStorage builds the storage for a deferred integer load: the bounds check
// has already run and `ea` holds the effective address, but the load (LDR) is
// deferred to the consuming op. On arm64 there are no memory operands to fold the
// load into, but deferring still lets the consumer pick the destination register
// and elide dead loads (WARP liftToRegInPlace). borrow >= 0 marks ea as local
// `borrow`'s pinned register read in place: consumers must not write or release
// it, and a local.set of that local materializes the load first (realizeLocalRefs).
func memRefStorage(ea Reg, disp int32, size int, signed, wide bool, borrow, aliasLocal int) storage {
	typ := mtI32
	if wide {
		typ = mtI64
	}
	sidx := size
	if signed {
		sidx |= 0x100
	}
	if aliasLocal >= 0 {
		sidx |= (aliasLocal + 1) << 10
	}
	return storage{kind: stMemRef, typ: typ, reg: ea, aux: uint32(disp), cval: shared.PackMemoryOperand(borrow, uint32(sidx))}
}

func (st storage) memDisp() int32 { return int32(st.aux) }

func (st storage) slotIndex() int { return int(st.aux) }

func (st storage) index() int { return int(st.aux) }

func (st storage) memFlags() uint32 { return shared.MemoryOperandFlags(st.cval) }

func (st storage) memSize() int { return int(st.memFlags() & 0xff) }

func (st storage) memSigned() bool { return st.memFlags()&0x100 != 0 }

func (st storage) memUXTW() bool { return st.memFlags()&0x200 != 0 }

func (st storage) memAliasLocal() int { return int(st.memFlags()>>10) - 1 }

func (st storage) withMemUXTW() storage {
	st.cval |= 0x200 << 32
	return st
}

// memBorrow returns the local whose pinned register serves as this deferred
// load's address, or -1 when the address register is owned.
func (st storage) memBorrow() int { return shared.MemoryOperandBorrow(st.cval) }

func (e *elem) elemKind() elemKind { return elemKind(e.st.meta >> elemKindShift) }

func (e *elem) setElemKind(kind elemKind) {
	e.st.meta = e.st.meta&^elemKindMask | uint8(kind)<<elemKindShift
}

func (e *elem) deferredOp() wOp { return wOp(e.st.aux) }

func (e *elem) deferredDepth() int16 { return int16(e.st.aux >> 8) }

// deferredStorage initializes a freshly allocated operand node in one value.
func deferredStorage(op wOp, typ machineType, left, right nodeID, depth int16, facts valueFacts) storage {
	return storage{
		cval: shared.PackOperandPair(left, right),
		aux:  uint32(op) | uint32(uint16(depth))<<8,
		typ:  typ,
		meta: uint8(ekDeferred)<<elemKindShift | uint8(facts&valueFactMask),
	}
}

func (e *elem) child0ID() nodeID { return nodeID(uint32(uint64(e.st.cval))) }

func (e *elem) child1ID() nodeID { return nodeID(uint32(uint64(e.st.cval) >> 32)) }

func (e *elem) setChildren(arg0, arg1 nodeID) {
	e.st.cval = shared.PackOperandPair(arg0, arg1)
}

// deferDepthOf is the subtree height contributed by an operand: its deferDepth
// when deferred, else 0 (a concrete value is a leaf).
func deferDepthOf(e *elem) int16 {
	if e != nil && e.elemKind() == ekDeferred {
		return e.deferredDepth()
	}
	return 0
}

// isDeferred reports whether e is an un-emitted operation.
func (e *elem) isDeferred() bool { return e.elemKind() == ekDeferred }

func (s *stack) chunkCount() int {
	if s.first == nil {
		return 0
	}
	if s.sidecar == nil {
		return 1
	}
	return 1 + len(s.sidecar.overflow)
}

func (s *stack) chunk(index int) *[]elem {
	if index == 0 {
		return &s.first
	}
	return &s.sidecar.overflow[index-1]
}

func (s *stack) mappedArena() *operandArena {
	if s.sidecar == nil {
		return nil
	}
	return s.sidecar.arena
}

func (s *stack) coldValues() []elemCold {
	if s.sidecar == nil {
		return nil
	}
	return s.sidecar.cold
}

func (s *stack) initWithArena(capHint int, arena *operandArena) {
	capHint = min(max(capHint, minStackArenaCap), shared.MaxOperandSlots)
	var first []elem
	if capHint == defaultStackArenaCap && arena == nil {
		if cached := idleInitialStackChunk.Swap(nil); cached != nil {
			first = cached[:0]
		}
	}
	if first == nil {
		first = operandArenaChunk(arena, capHint)
	}
	next, geometric := stackArenaGrowthCaps(capHint)
	*s = stack{
		first:            first,
		nextChunkCap:     uint16(next),
		nextGeometricCap: uint16(geometric),
	}
	if arena != nil {
		s.sidecar = &stackSidecar{arena: arena}
	}
	s.initSentinel()
}

// cacheInitialChunk ends this stack's ownership before publishing its buffer.
// Call only after the compiler has finished and severed pending node references.
func (s *stack) cacheInitialChunk() {
	if s.mappedArena() != nil || cap(s.first) != defaultStackArenaCap {
		return
	}
	chunk := (*initialStackChunk)(s.first[:defaultStackArenaCap])
	s.first = nil
	s.head = nil
	idleInitialStackChunk.CompareAndSwap(nil, chunk)
}

func stackArenaGrowthCaps(firstCap int) (next, geometric int) {
	if firstCap < defaultStackArenaCap {
		// Fill to the next power-of-two total, then double the total.
		// A one-node underestimate must not triple retained small arenas.
		total := minStackArenaCap
		for total <= firstCap {
			total *= 2
		}
		return total - firstCap, total
	}
	total, geometric := defaultStackArenaCap, defaultStackArenaCap*2
	for total < firstCap {
		total += geometric
		if geometric < maxStackChunkCap {
			geometric *= 2
			if geometric > maxStackChunkCap {
				geometric = maxStackChunkCap
			}
		}
	}
	if remainder := total - firstCap; remainder > 0 {
		return remainder, geometric
	}
	next = geometric
	if geometric < maxStackChunkCap {
		geometric *= 2
		if geometric > maxStackChunkCap {
			geometric = maxStackChunkCap
		}
	}
	return next, geometric
}

func (s *stack) initSentinel() {
	s.cur = 0
	s.first = append(s.first[:0], elem{})
	s.head = &s.first[0]
	s.head.prev, s.head.next = sentinelNodeID, sentinelNodeID
	s.freeHead = nilNodeID
	s.pendingDeferred = 0
	s.maxPending = 0
	s.rewindPending = false
}

// reset rewinds the stack to empty for reuse by the next function in a module
// compile, preserving the arena's backing capacity so the common case allocates
// nothing per function. The prior function's nodes are dead by the time this is
// called (its code is already emitted). alloc rezeroes every reused chunk slot,
// so no stale fields survive.
func (s *stack) reset() {
	if s.sidecar != nil {
		clear(s.sidecar.cold[:cap(s.sidecar.cold)])
		s.sidecar.cold = s.sidecar.cold[:0]
	}
	s.initSentinel()
}

func (s *stack) elemCold(e *elem) *elemCold {
	if e.st.typ != mtCustom || e.st.cval == 0 {
		return nil
	}
	return &s.sidecar.cold[e.st.cval-1]
}

func (s *stack) clearElemCold(e *elem) {
	if cold := s.elemCold(e); cold != nil {
		*cold = elemCold{}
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

func (s *stack) node(id nodeID) *elem {
	// Coordinate zero wraps outside the first chunk, which also keeps
	// overflow IDs off the fast path. The sentinel is the first element.
	index := int(id - 1)
	if index < len(s.first) {
		return &s.first[index]
	}
	return s.overflowNode(id)
}

func (s *stack) overflowNode(id nodeID) *elem {
	if id <= sentinelNodeID {
		return nil
	}
	return &s.sidecar.overflow[id.Chunk()-1][id.Slot()]
}

// id resolves a tape node back to its coordinate even when the node has
// been detached from the schedule. Register owners use coordinates because
// the tape itself owns the backing storage.
func (s *stack) id(node *elem) nodeID {
	const nodeBytes = unsafe.Sizeof(elem{})
	address := uintptr(unsafe.Pointer(node))
	offset := address - uintptr(unsafe.Pointer(unsafe.SliceData(s.first)))
	if offset < uintptr(len(s.first))*nodeBytes {
		return nodeID(offset/nodeBytes + 1)
	}
	return s.overflowID(address)
}

func (s *stack) prev(e *elem) *elem { return s.node(e.prev) }

func (s *stack) next(e *elem) *elem { return s.node(e.next) }

func (s *stack) arg0(e *elem) *elem { return s.node(e.child0ID()) }

func (s *stack) arg1(e *elem) *elem { return s.node(e.child1ID()) }

// alloc returns a stable ID and fresh zeroed node from the arena.
func (s *stack) alloc() (nodeID, *elem) {
	if s.freeHead != nilNodeID {
		id := s.freeHead
		e := s.node(id)
		s.freeHead = e.prev
		*e = elem{}
		return id, e
	}
	chunk := s.chunk(int(s.cur))
	if len(*chunk) == cap(*chunk) {
		chunk = s.grow()
	}
	*chunk = append(*chunk, elem{})
	slot := len(*chunk) - 1
	id := shared.NewOperandID(int(s.cur), slot)
	return id, &(*chunk)[slot]
}

// grow advances to an empty overflow chunk, retaining existing node addresses.
func (s *stack) grow() *[]elem {
	if s.cur == shared.MaxOperandChunk {
		panic("arm64: operand arena exceeds compact chunk domain")
	}
	if s.sidecar == nil {
		s.sidecar = &stackSidecar{}
	}
	index := int(s.cur)
	if index == len(s.sidecar.overflow) {
		s.sidecar.overflow = append(s.sidecar.overflow, operandArenaChunk(s.sidecar.arena, int(s.nextChunkCap)))
		s.nextChunkCap = s.nextGeometricCap
		if s.nextGeometricCap < maxStackChunkCap {
			s.nextGeometricCap = min(s.nextGeometricCap*2, maxStackChunkCap)
		}
	}
	s.cur++
	// The driver attempts reclamation after the current instruction returns.
	if !profileEnabled && !regallocCheckEnabled {
		s.rewindPending = true
	}
	chunk := &s.sidecar.overflow[index]
	*chunk = (*chunk)[:0]
	return chunk
}

// recycle makes an already-unlinked node available to the next allocation.
// IDs, unlike pointers, remain stable when an arena slot is reused. Callers
// must not retain a reference to e after this point.
func (s *stack) recycle(id nodeID, e *elem) {
	e.prev, e.next = s.freeHead, nilNodeID
	s.freeHead = id
}

// push appends e as the new top of the stack and returns it.
func (s *stack) push(id nodeID, e *elem) *elem {
	lastID := s.head.prev
	last := s.node(lastID)
	e.prev, e.next = lastID, sentinelNodeID
	last.next, s.head.prev = id, id
	if e.isDeferred() {
		if s.pendingDeferred == maxPendingNodes {
			panic("arm64: pending operand packet exceeds hard node limit")
		}
		s.pendingDeferred++
		if s.pendingDeferred > s.maxPending {
			s.maxPending = s.pendingDeferred
		}
	}
	return e
}

// pushValue pushes a concrete value with the given storage.
func (s *stack) pushValue(st storage) *elem {
	// Constants materialize through W-register writes. Record the proof only
	// for concrete values, not deferred nodes that share this storage payload.
	if st.kind == stConst && st.typ == mtI32 {
		st.setValueFacts(st.valueFacts() | factUpper32Zero)
	}
	id, e := s.alloc()
	e.st = st
	e.setElemKind(ekValue)
	return s.push(id, e)
}

// back returns the top element, or nil when empty.
func (s *stack) back() *elem {
	if s.head.prev == sentinelNodeID {
		return nil
	}
	return s.node(s.head.prev)
}

// erase unlinks e from the physical list (used when a node is condensed away or
// consumed). It does not touch parent/sibling links.
func (s *stack) erase(e *elem) {
	if e.isDeferred() {
		s.removePendingDeferred()
	}
	s.prev(e).next, s.next(e).prev = e.next, e.prev
	e.prev, e.next = nilNodeID, nilNodeID
	// The current instruction can still hold detached nodes. Request a rewind
	// only after it returns to the top-level driver and checks ownership.
	if !profileEnabled && !regallocCheckEnabled && s.cur != 0 && s.head.next == sentinelNodeID {
		s.rewindPending = true
	}
}

func (s *stack) removePendingDeferred() {
	if s.pendingDeferred == 0 {
		panic("arm64: pending operand packet accounting underflow")
	}
	s.pendingDeferred--
}

func (f *fn) boundPendingPacket() {
	for f.s.pendingDeferred >= defaultPendingNodes {
		root := f.s.oldestDeferredRoot()
		if root == nil {
			panic("arm64: pending operand packet has no deferred root")
		}
		before := f.s.pendingDeferred
		f.materialize(root)
		if f.s.pendingDeferred >= before {
			panic("arm64: pending operand packet did not make progress")
		}
		f.stats.peep("pending-packet-cap")
	}
}

// baseOfValentBlock walks the left spine of the valent block rooted at `root`
// down to its deepest leaf — the physical bottom of the block. Mirrors WARP's
// findBaseOfValentBlock.
func (s *stack) baseOfValentBlock(root *elem) *elem {
	top := root
	for top.isDeferred() {
		top = s.arg0(top)
	}
	return top
}

// pushBinOp pushes a deferred binary operation over the top two valent blocks:
// the right operand is the current top block, the left is the block below it.
// Guard-mode div/rem resolves pending traps now; other ops wait for a sink.
func (f *fn) pushBinOp(op wOp, typ machineType) {
	rightID := f.s.head.prev
	right := f.s.node(rightID)
	leftID := f.s.baseOfValentBlock(right).prev
	left := f.s.node(leftID)
	// Constant-fold when both operands are constants (WARP tryConstantPropagation).
	if right.elemKind() == ekValue && right.st.kind == stConst &&
		left.elemKind() == ekValue && left.st.kind == stConst {
		if foldable(op) {
			f.stats.peep("const-fold")
			v := foldBin(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.erase(left)
			f.pushValue(storage{kind: stConst, typ: typ, cval: v})
			return
		}
		if isCompare(op) {
			// typ carries the operand width; a compare's result is always i32.
			f.stats.peep("const-fold")
			v := foldCompare(op, left.st.cval, right.st.cval, typ.is64())
			f.erase(right)
			f.erase(left)
			f.pushValue(storage{kind: stConst, typ: mtI32, cval: v})
			return
		}
	}
	// One-constant algebraic simplification + strength reduction (P4): identities
	// collapse without emitting a node; expensive ops rewrite to cheaper ones.
	if right.elemKind() == ekValue && right.st.kind == stConst {
		if op2, done := f.simplifyConstRHS(op, typ, left, right); done {
			f.stats.peep("alu-identity")
			return
		} else if op2 != op {
			f.stats.peep("strength-reduce")
			op = op2 // strength-reduced (mul 2ⁿ → shl, div_u 2ⁿ → shr_u, rem_u 2ⁿ → and)
		}
	}
	if f.simplifySameOperand(op, typ, left, right) {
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
	f.boundPendingPacket()
	id, node := f.s.alloc()
	facts := valueFacts(0)
	if f.opt(optValueFacts) {
		facts = deferredResultFacts(op, typ)
	}
	node.st = deferredStorage(op, typ, leftID, rightID, 1+max16(deferDepthOf(left), deferDepthOf(right)), facts)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	f.s.push(id, node)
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
	if left.elemKind() != ekValue || right.elemKind() != ekValue {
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
	operandID := f.s.head.prev
	operand := f.s.node(operandID)
	// Constant-fold clz/ctz/popcnt/eqz and the width conversions over a constant.
	if operand.elemKind() == ekValue && operand.st.kind == stConst {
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
	f.boundPendingPacket()
	id, node := f.s.alloc()
	facts := valueFacts(0)
	if f.opt(optValueFacts) {
		facts = deferredResultFacts(op, typ)
	}
	node.st = deferredStorage(op, typ, operandID, nilNodeID, 1+deferDepthOf(operand), facts)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		f.rememberProfileNode(node)
	}
	f.s.push(id, node)
}
