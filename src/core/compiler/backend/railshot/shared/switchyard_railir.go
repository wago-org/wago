// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import "math/bits"

// RailOp identifies a Level-2 RailIR SSA operation.
type RailOp uint8

const (
	RailOpNop RailOp = iota
	RailOpParam
	RailOpConst
	RailOpPhi
	RailOpAdd
	RailOpSub
	RailOpMul
	RailOpDivS
	RailOpDivU
	RailOpShl
	RailOpLoad
	RailOpStore
	RailOpArrayLen
	RailOpStructGet
	RailOpStructSet
	RailOpDecodeRefBase
	RailOpDecodeRefInterior
	RailOpCall
	RailOpBranch
	RailOpThrow
)

// RematKind classifies how an evicted RailIR ValueID can be recreated without
// allocating a HomeID spill slot.
type RematKind uint8

const (
	RematNone      RematKind = iota
	RematClosed              // constant or X26 + encodable_const (0 live ValueID inputs)
	RematDependent           // depth-1 HostPtr(W_ptr) or DecodeRefBase(v_ref) (requires input live + valid epoch)
)

// ValNode is the 16-byte persistent Level-2 SSA node.
type ValNode struct {
	Op      RailOp
	Width   uint8  // 4, 8, or 16
	Flags   uint16 // ValFlag*
	BlockID uint16
	Arg0    uint16 // ValueID or ExtraArgs offset
	Arg1    uint16 // ValueID or secondary operand
	Aux     uint32 // immediate, offset, memID, or const32
}

const (
	ValFlagDead       uint16 = 1 << iota
	ValFlagOpaquePhi         // unsealed loop phi during Sweep 1
	ValFlagIsGCRef           // tracked WasmGC reference
	ValFlagImmutable         // immutable WasmGC field/array.len
	ValFlagInvariant         // proved loop-invariant
	ValFlagSideEffect        // observable effect / trap / call / store
)

// ValueSidecar is the 4-byte per-node sidecar retained from Sweep 2 through
// Sweep 3b so HomeID -> PhysOffset and Remat lookups remain valid during slot
// packing and native emission.
type ValueSidecar struct {
	HomeID     uint16 // 0 = no home allocated
	DesiredReg PhysReg
	Remat      RematKind
}

// DomFactKind identifies one dominance-anchored proof in DominatorFactTable.
type DomFactKind uint8

const (
	FactNoOOB               DomFactKind = iota + 1 // [off, off+width) in-bounds on memID
	FactNaturallyAligned                           // strictly from arithmetic KnownTZ (never memarg.align!)
	FactNonNull                                    // refVal != null
	FactNoDivZero                                  // divVal != 0
	FactNoSignedDivOverflow                        // !(numVal == MIN && divVal == -1)
	FactFreshNursery                               // newly allocated <= 8 KiB nursery object (killed at safepoints)
)

// DomFact is a witness-block-stamped proof record.
type DomFact struct {
	Kind       DomFactKind
	Width      uint8
	WitnessBlk uint16
	Val0       uint16 // baseVal / addrVal / refVal / divVal / numVal
	Val1       uint16 // divVal for FactNoSignedDivOverflow (0 otherwise)
	Offset     uint32 // byte offset for FactNoOOB
}

// BlockMeta is the 24-byte persistent CFG block descriptor.
type BlockMeta struct {
	IDom       uint16 // immediate dominator block index (0 for entry)
	LoopID     uint16 // innermost enclosing loop ID + 1 (0 if outside loops)
	FirstInst  uint16
	InstCount  uint16
	PredStart  uint16
	PredCount  uint16
	SuccStart  uint16
	SuccCount  uint16
	Depth      uint16
	Flags      uint16
	_          uint32
}

// LoopMeta is the 32-byte persistent loop descriptor.
type LoopMeta struct {
	FixedHazardGP uint64
	Weight        uint32
	HeaderBlk     uint16
	PreheaderBlk  uint16
	ParentLoop    uint16 // 0xFFFF if top-level
	Depth         uint16
	HasCall       bool
	HasThrow      bool
	HasStore      bool
	HasBulkOrAtom bool
	HasSafepoint  bool
	_             [7]byte
}

// RailRegion is a bounded Level-2 RailIR optimization & allocation unit backed
// by a CapacitySpec (never silently exceeding any integer width or table cap).
type RailRegion struct {
	Spec     CapacitySpec
	Nodes    []ValNode
	Sidecar  []ValueSidecar
	Blocks   []BlockMeta
	Loops    []LoopMeta
	Facts    []DomFact
	GVNMap   map[gvnKey]uint16 // bounded by Spec.GVNSlots
	Succs    []uint16
}

type gvnKey struct {
	op    RailOp
	width uint8
	arg0  uint16
	arg1  uint16
	aux   uint32
}

// NewRailRegion initializes a bounded RailRegion for spec.
func NewRailRegion(spec CapacitySpec) *RailRegion {
	return &RailRegion{
		Spec:    spec,
		Nodes:   make([]ValNode, 1, min(64, spec.MaxNodes)), // index 0 is NoValueID sentinel
		Sidecar: make([]ValueSidecar, 1, min(64, spec.MaxNodes)),
		GVNMap:  make(map[gvnKey]uint16),
	}
}

// AddBlock appends a CFG block, failing closed with ErrArenaExhausted at MaxBlocks.
func (r *RailRegion) AddBlock(b BlockMeta) (uint16, error) {
	if len(r.Blocks) >= r.Spec.MaxBlocks {
		return 0, ErrArenaExhausted
	}
	id := uint16(len(r.Blocks))
	r.Blocks = append(r.Blocks, b)
	return id, nil
}

// AddLoop appends a loop descriptor, failing closed with ErrArenaExhausted at MaxLoops.
func (r *RailRegion) AddLoop(l LoopMeta) (uint16, error) {
	if len(r.Loops) >= r.Spec.MaxLoops {
		return 0, ErrArenaExhausted
	}
	id := uint16(len(r.Loops))
	r.Loops = append(r.Loops, l)
	return id, nil
}

// AddNode appends an SSA ValNode with optional ScopedGVN deduplication for pure ops.
func (r *RailRegion) AddNode(n ValNode, pure bool) (uint16, error) {
	if pure && n.Flags&ValFlagSideEffect == 0 && len(r.GVNMap) < r.Spec.GVNSlots {
		k := gvnKey{op: n.Op, width: n.Width, arg0: n.Arg0, arg1: n.Arg1, aux: n.Aux}
		if existing, ok := r.GVNMap[k]; ok && r.Dominates(r.Nodes[existing].BlockID, n.BlockID) {
			return existing, nil
		}
		id, err := r.appendNodeRaw(n)
		if err != nil {
			return 0, err
		}
		r.GVNMap[k] = id
		return id, nil
	}
	return r.appendNodeRaw(n)
}

func (r *RailRegion) appendNodeRaw(n ValNode) (uint16, error) {
	if len(r.Nodes) >= r.Spec.MaxNodes {
		return 0, ErrArenaExhausted
	}
	id := uint16(len(r.Nodes))
	r.Nodes = append(r.Nodes, n)
	r.Sidecar = append(r.Sidecar, ValueSidecar{DesiredReg: PhysRegNone})
	return id, nil
}

// RecordFact records a dominance-anchored fact; optional cache degrades locally
// (ignores new facts) once Spec.FactSlots is full without aborting compilation.
func (r *RailRegion) RecordFact(f DomFact) bool {
	if len(r.Facts) >= r.Spec.FactSlots {
		return false
	}
	r.Facts = append(r.Facts, f)
	return true
}

// Dominates reports whether block a dominates block b using the IDom tree.
func (r *RailRegion) Dominates(a, b uint16) bool {
	if int(a) >= len(r.Blocks) || int(b) >= len(r.Blocks) {
		return false
	}
	cur := b
	for steps := 0; steps <= len(r.Blocks); steps++ {
		if cur == a {
			return true
		}
		if cur == 0 {
			return false
		}
		cur = r.Blocks[cur].IDom
	}
	return false
}

// HasDominatingFact reports whether a matching fact's witness block dominates destBlk.
func (r *RailRegion) HasDominatingFact(kind DomFactKind, val0, val1 uint16, off uint32, width uint8, destBlk uint16) bool {
	for _, f := range r.Facts {
		if f.Kind != kind || f.Val0 != val0 {
			continue
		}
		if kind == FactNoSignedDivOverflow && f.Val1 != val1 {
			continue
		}
		if kind == FactNoOOB && (off < f.Offset || off+uint32(width) > f.Offset+uint32(f.Width)) {
			continue
		}
		if kind == FactNaturallyAligned && f.Width < width {
			continue
		}
		if r.Dominates(f.WitnessBlk, destBlk) {
			return true
		}
	}
	return false
}

// IsNonTrappingAt evaluates Switchyard's dominance-anchored trap predicate for
// node id executed at destBlk:
//   - RailOpDivS requires BOTH NoDivZero AND NoSignedDivOverflow.
//   - RailOpDivU requires NoDivZero.
//   - RailOpLoad / RailOpStore require NoOOB.
//   - RailOpArrayLen / RailOpStructGet / RailOpStructSet require NonNull.
func (r *RailRegion) IsNonTrappingAt(id uint16, destBlk uint16) bool {
	if int(id) >= len(r.Nodes) {
		return false
	}
	n := r.Nodes[id]
	switch n.Op {
	case RailOpParam, RailOpConst, RailOpPhi, RailOpAdd, RailOpSub, RailOpMul, RailOpShl, RailOpDecodeRefBase, RailOpDecodeRefInterior:
		return true
	case RailOpDivU:
		return r.HasDominatingFact(FactNoDivZero, n.Arg1, 0, 0, 0, destBlk)
	case RailOpDivS:
		return r.HasDominatingFact(FactNoDivZero, n.Arg1, 0, 0, 0, destBlk) &&
			r.HasDominatingFact(FactNoSignedDivOverflow, n.Arg0, n.Arg1, 0, 0, destBlk)
	case RailOpLoad, RailOpStore:
		return r.HasDominatingFact(FactNoOOB, n.Arg0, 0, n.Aux, n.Width, destBlk)
	case RailOpArrayLen, RailOpStructGet, RailOpStructSet:
		return r.HasDominatingFact(FactNonNull, n.Arg0, 0, 0, 0, destBlk)
	default:
		return false
	}
}

// CanHoistLoadToPreheader evaluates Switchyard's 5-Part Shared Load-Hoisting
// Predicate (identical for linear memory loads and WasmGC array.len / struct.get):
//  1. Address/reference operand is loop-invariant at Preheader(L).
//  2. Loaded contents are invariant across all loop effects (or WasmGC immutable).
//  3. Safe at Preheader(L): either IsNonTrappingAt(load, Preheader(L)) holds, OR
//     executes unconditionally in L's first-iteration entry block before any branch/effect.
//  4. Runtime base, bounds, and GC relocation epochs remain valid across L.
//  5. Weighted loop savings exceed register-pressure / lifetime-extension cost.
func (r *RailRegion) CanHoistLoadToPreheader(loadID uint16, loopID uint16, addrInvariant, uncondInHeader, epochsValid bool, pressureCost int32) bool {
	if int(loadID) >= len(r.Nodes) || int(loopID) >= len(r.Loops) {
		return false
	}
	n := r.Nodes[loadID]
	l := r.Loops[loopID]
	// Part 1: address/ref invariant
	if !addrInvariant {
		return false
	}
	// Part 2: contents invariant across loop effects (or immutable WasmGC field/len)
	contentsInvariant := (n.Flags&ValFlagImmutable != 0) || (!l.HasStore && !l.HasCall && !l.HasBulkOrAtom)
	if !contentsInvariant {
		return false
	}
	// Part 3: safe to execute at Preheader(L)
	safeAtPreheader := r.IsNonTrappingAt(loadID, l.PreheaderBlk) || uncondInHeader
	if !safeAtPreheader {
		return false
	}
	// Part 4: base/bounds/GC relocation epochs valid across L
	if !epochsValid || (n.Op != RailOpLoad && l.HasSafepoint) {
		return false
	}
	// Part 5: weighted loop savings exceed pressure cost
	return int32(l.Weight)*2 > pressureCost
}

// CanEliminateOverwrittenStore checks Switchyard's Prior-Witness Overwrite DSE
// rule: S1 before same-block S2 (same base, off, width) may be deleted iff a
// prior dominating witness establishes IsNonTrappingAt(S1, S1.BlockID) and zero
// intervening instructions have traps, throws, calls, branches, or may-alias reads.
func (r *RailRegion) CanEliminateOverwrittenStore(s1ID, s2ID uint16, hasInterveningEffectOrRead bool) bool {
	if hasInterveningEffectOrRead || int(s1ID) >= len(r.Nodes) || int(s2ID) >= len(r.Nodes) {
		return false
	}
	s1, s2 := r.Nodes[s1ID], r.Nodes[s2ID]
	if s1.Op != RailOpStore || s2.Op != RailOpStore || s1.BlockID != s2.BlockID {
		return false
	}
	if s1.Arg0 != s2.Arg0 || s1.Aux != s2.Aux || s1.Width != s2.Width {
		return false
	}
	return r.IsNonTrappingAt(s1ID, s1.BlockID)
}

// ComputeLoopForestLiveness implements the 2-pass direct-child loop-forest
// liveness algorithm (SSA Book Alg. 7.3) over compact CrossID bitsets:
//   - Pass 1 (reverse postorder / bottom-up): propagate LiveIn across acyclic
//     DAG edges, collecting UsedInLoop for every loop header.
//   - Pass 2 (top-down over loop tree): propagate each loop header's LiveIn to
//     every block inside that loop so backedge liveness is exact without
//     general fixed-point iteration!
func ComputeLoopForestLiveness(numBlocks int, succs [][]int, blockLoop []int, loopHeader []int, loopParent []int, useBits, defBits []uint64) (liveIn []uint64) {
	liveIn = make([]uint64, numBlocks)
	liveOut := make([]uint64, numBlocks)

	// Pass 1: reverse-order DAG propagation (skipping backedges to enclosing headers).
	for b := numBlocks - 1; b >= 0; b-- {
		var out uint64
		for _, s := range succs[b] {
			if s <= b {
				continue // backedge handled in Pass 2
			}
			out |= liveIn[s]
		}
		liveOut[b] = out
		liveIn[b] = useBits[b] | (out &^ defBits[b])
	}

	// Pass 2: propagate loop-header LiveIn down into every block inside each loop
	// (outermost loops first so nested loops inherit outer live-through values).
	numLoops := len(loopHeader)
	for l := 0; l < numLoops; l++ {
		hdr := loopHeader[l]
		hdrLive := liveIn[hdr]
		if hdrLive == 0 {
			continue
		}
		for b := 0; b < numBlocks; b++ {
			if blockInLoop(blockLoop[b], l, loopParent) && b != hdr {
				liveIn[b] |= hdrLive &^ defBits[b]
				liveOut[b] |= hdrLive
			}
		}
	}
	_ = bits.OnesCount64(0)
	return liveIn
}

func blockInLoop(curLoop, targetLoop int, loopParent []int) bool {
	for curLoop >= 0 {
		if curLoop == targetLoop {
			return true
		}
		curLoop = loopParent[curLoop]
	}
	return false
}
