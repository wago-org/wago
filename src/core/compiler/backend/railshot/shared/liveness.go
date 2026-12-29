// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// T1LiveEntry records the exact conservative live-local bitmask immediately
// AFTER the instruction at bytecode offset Off (relative to function body start).
type T1LiveEntry struct {
	Off  uint32
	Live uint64
}

type t1LiveOp struct {
	off      uint32
	op       byte
	imm      uint32 // local index, branch label, or loop index (for op==0x03)
	tabStart uint32 // for br_table
	tabCount uint32
}

// T1LocalLiveness holds pooled, per-function loop-aware backward liveness for
// Tier 1 Valent Block compilation (locals 0..63). All slices are reused across
// functions via Reset/Compute with zero O(module) memory retention.
type T1LocalLiveness struct {
	Valid             bool
	HasLoop           bool
	LiveAtEntry       uint64 // locals live at function entry (dead declared locals can skip zero-init)
	SingleWriteDom    uint64 // locals whose single write strictly dominates all reads (or read-only params)
	Entries           []T1LiveEntry
	ops               []t1LiveOp
	brTargets         []uint32
	loopReadMasks     []uint64
	loopActiveIndexes []int
	endLoopIdx        []int32
}

// Reset clears the liveness state while retaining pooled slice capacity.
func (l *T1LocalLiveness) Reset() {
	l.Valid = false
	l.HasLoop = false
	l.LiveAtEntry = ^uint64(0)
	l.SingleWriteDom = 0
	l.Entries = l.Entries[:0]
	l.ops = l.ops[:0]
	l.brTargets = l.brTargets[:0]
	l.loopReadMasks = l.loopReadMasks[:0]
	l.loopActiveIndexes = l.loopActiveIndexes[:0]
	l.endLoopIdx = l.endLoopIdx[:0]
}

// Trim releases oversized scratch slices back to GC after giant functions.
func (l *T1LocalLiveness) Trim() {
	if cap(l.Entries) > 1024 {
		l.Entries = nil
	}
	if cap(l.ops) > 2048 {
		l.ops = nil
	}
	if cap(l.brTargets) > 256 {
		l.brTargets = nil
	}
	if cap(l.loopReadMasks) > 64 {
		l.loopReadMasks = nil
	}
	if cap(l.loopActiveIndexes) > 32 {
		l.loopActiveIndexes = nil
	}
	if cap(l.endLoopIdx) > 2048 {
		l.endLoopIdx = nil
	}
}

// Compute runs an O(N) loop-aware backward liveness pass over a validated Wasm
// function body (locals 0..63). Any local in conservativeMask is treated as
// live at every call/end point (e.g., conservative GC roots).
//
// Soundness for loops: during the forward decode, every local read anywhere
// inside a loop L (including nested loops) is recorded in loopReadMasks[L].
// During the backward pass, while inside loop L, loopReadMasks[L] is unioned
// into the live set at every call/end/branch inside L — guaranteeing that any
// local potentially read on a backedge iteration is NEVER marked dead inside L,
// while still allowing dead-local elision for locals only used outside L or
// dead after L exits.
func (l *T1LocalLiveness) Compute(body []byte, nParams, nLocals int, conservativeMask uint64, classifier *wasm.ModuleInstructionClassifier) bool {
	l.Reset()
	if nLocals <= 0 || nLocals > 64 || len(body) == 0 || classifier == nil {
		return false
	}
	// Cap huge bodies so T1 stays blazing fast on giant generated dispatchers.
	if len(body) > 16384 {
		return false
	}

	var writeCount [64]uint8
	var readBeforeWrite uint64
	var writtenInEntry uint64
	var anyWrite uint64
	ctrlDepth := 0
	// Track which control frames on the forward stack are loops (-1 = non-loop, >=0 = loopIdx).
	var fwdCtrlBuf [32]int
	fwdCtrl := fwdCtrlBuf[:0]

	scan := wasm.NewReader(body)
	var clsImm wasm.InstructionImmediate
	for scan.HasNext() {
		off := uint32(scan.Offset())
		op, err := scan.Byte()
		if err != nil {
			return false
		}
		switch op {
		case 0x06, 0x1F: // try, try_table -> decline (EH edges)
			return false
		case 0x02, 0x04: // block, if
			if err := classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return false
			}
			ctrlDepth++
			fwdCtrl = append(fwdCtrl, -1)
			l.ops = append(l.ops, t1LiveOp{off: off, op: op})
		case 0x03: // loop
			if err := classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return false
			}
			l.HasLoop = true
			ctrlDepth++
			loopIdx := len(l.loopReadMasks)
			l.loopReadMasks = append(l.loopReadMasks, 0)
			l.loopActiveIndexes = append(l.loopActiveIndexes, loopIdx)
			fwdCtrl = append(fwdCtrl, loopIdx)
			l.ops = append(l.ops, t1LiveOp{off: off, op: op, imm: uint32(loopIdx)})
		case 0x05: // else
			l.ops = append(l.ops, t1LiveOp{off: off, op: op})
		case 0x0B: // end
			if len(fwdCtrl) > 0 {
				top := fwdCtrl[len(fwdCtrl)-1]
				fwdCtrl = fwdCtrl[:len(fwdCtrl)-1]
				ctrlDepth--
				if top >= 0 && len(l.loopActiveIndexes) > 0 {
					l.loopActiveIndexes = l.loopActiveIndexes[:len(l.loopActiveIndexes)-1]
				}
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op})
		case 0x00, 0x0F, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15: // unreachable, return, call, call_indirect, return_call*, call_ref*
			if err := classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return false
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op})
		case 0x0C, 0x0D, 0xD5, 0xD6: // br, br_if, br_on_null, br_on_non_null
			lbl, err := scan.U32()
			if err != nil {
				return false
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op, imm: lbl})
		case 0x0E: // br_table
			cnt, err := scan.U32()
			if err != nil {
				return false
			}
			tStart := uint32(len(l.brTargets))
			for j := uint32(0); j <= cnt; j++ {
				lbl, err := scan.U32()
				if err != nil {
					return false
				}
				l.brTargets = append(l.brTargets, lbl)
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op, tabStart: tStart, tabCount: cnt + 1})
		case 0x20: // local.get
			idx, err := scan.U32()
			if err != nil {
				return false
			}
			if idx < 64 {
				bit := uint64(1) << idx
				if anyWrite&bit == 0 {
					readBeforeWrite |= bit
				}
				for _, li := range l.loopActiveIndexes {
					l.loopReadMasks[li] |= bit
				}
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op, imm: idx})
		case 0x21, 0x22: // local.set, local.tee
			idx, err := scan.U32()
			if err != nil {
				return false
			}
			if idx < 64 {
				bit := uint64(1) << idx
				if writeCount[idx] < 2 {
					writeCount[idx]++
				}
				if ctrlDepth == 0 && anyWrite&bit == 0 && readBeforeWrite&bit == 0 {
					writtenInEntry |= bit
				}
				anyWrite |= bit
			}
			l.ops = append(l.ops, t1LiveOp{off: off, op: op, imm: idx})
		case 0xFB:
			sub, err := scan.U32()
			if err != nil {
				return false
			}
			if sub == 24 || sub == 25 { // br_on_cast / br_on_cast_fail
				if _, err := scan.Byte(); err != nil {
					return false
				}
				lbl, err := scan.U32()
				if err != nil {
					return false
				}
				if _, _, err := scan.RefHeapType(); err != nil {
					return false
				}
				if _, _, err := scan.RefHeapType(); err != nil {
					return false
				}
				l.ops = append(l.ops, t1LiveOp{off: off, op: 0x0D, imm: lbl})
			} else {
				switch sub {
				case 0, 1, 6, 7, 11, 12, 13, 14, 16:
					if _, err := scan.U32(); err != nil {
						return false
					}
				case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
					if _, err := scan.U32(); err != nil {
						return false
					}
					if _, err := scan.U32(); err != nil {
						return false
					}
				case 20, 21, 22, 23:
					if _, _, err := scan.RefHeapType(); err != nil {
						return false
					}
				case 15, 26, 27, 28, 29, 30:
				default:
					return false
				}
			}
		default:
			if err := classifier.ClassifyInto(scan, op, &clsImm); err != nil {
				return false
			}
		}
	}
	if len(l.ops) == 0 {
		return false
	}

	// Compute strictly-dominating single-write locals (soundness invariant #2):
	// - Parameters never written (writeCount == 0): immutable everywhere.
	// - Non-params written exactly once at entry depth 0 before any read:
	//   that single write strictly dominates every read.
	var singleDom uint64
	for i := 0; i < nLocals; i++ {
		bit := uint64(1) << uint(i)
		if i < nParams && writeCount[i] == 0 {
			singleDom |= bit
		} else if i >= nParams && writeCount[i] == 1 && writtenInEntry&bit != 0 {
			singleDom |= bit
		}
	}
	l.SingleWriteDom = singleDom

	// Precompute the matching loop index for each `end` that closes a `loop`
	// so the backward pass knows when it enters/exits a loop body (zero alloc).
	var loopStackBuf [32]int
	loopStack := loopStackBuf[:0]
	if l.HasLoop {
		nOps := len(l.ops)
		if cap(l.endLoopIdx) < nOps {
			l.endLoopIdx = make([]int32, nOps)
		} else {
			l.endLoopIdx = l.endLoopIdx[:nOps]
		}
		for idx := range l.endLoopIdx {
			l.endLoopIdx[idx] = -1
		}
		for idx, o := range l.ops {
			switch o.op {
			case 0x02, 0x04:
				loopStack = append(loopStack, -1)
			case 0x03:
				loopStack = append(loopStack, int(o.imm))
			case 0x0B:
				if len(loopStack) > 0 {
					top := loopStack[len(loopStack)-1]
					loopStack = loopStack[:len(loopStack)-1]
					if top >= 0 {
						l.endLoopIdx[idx] = int32(top)
					}
				}
			}
		}
	}

	// Single O(N) backward pass over l.ops.
	type liveFrame struct {
		afterLive  uint64 // liveness on branching to this frame's target
		elseLive   uint64
		hasElse    bool
		isLoop     bool
		loopMask   uint64
		prevLoopOr uint64
		prevExitOr uint64
	}
	var ctrlBuf [32]liveFrame
	ctrl := ctrlBuf[:0]
	var live uint64
	var activeLoopReadMask uint64 // union of loopReadMasks + reachable exits of all enclosing loops
	var enclosingExitMask uint64  // union of afterLive for all currently enclosing control frames

	for i := len(l.ops) - 1; i >= 0; i-- {
		o := l.ops[i]
		switch o.op {
		case 0x0B: // end
			effLive := live | activeLoopReadMask | conservativeMask
			l.Entries = append(l.Entries, T1LiveEntry{Off: o.off, Live: effLive})
			prevExit := enclosingExitMask
			if l.HasLoop && l.endLoopIdx[i] >= 0 {
				li := int(l.endLoopIdx[i])
				// A loop body may exit via fallthrough (live) OR via br/br_if/br_table
				// to any enclosing block (enclosingExitMask), OR read locals on a
				// backedge (loopReadMasks[li]). Union all three so no local live at
				// any loop exit or backedge can ever be marked dead inside the loop.
				lMask := l.loopReadMasks[li] | live | enclosingExitMask
				prevOr := activeLoopReadMask
				activeLoopReadMask |= lMask
				enclosingExitMask |= activeLoopReadMask
				ctrl = append(ctrl, liveFrame{
					afterLive:  activeLoopReadMask,
					isLoop:     true,
					loopMask:   lMask,
					prevLoopOr: prevOr,
					prevExitOr: prevExit,
				})
			} else {
				after := live | activeLoopReadMask
				enclosingExitMask |= after
				ctrl = append(ctrl, liveFrame{afterLive: after, prevExitOr: prevExit})
			}
		case 0x05: // else
			if len(ctrl) == 0 {
				l.Entries = l.Entries[:0]
				return false
			}
			top := &ctrl[len(ctrl)-1]
			top.elseLive = live
			top.hasElse = true
			live = top.afterLive
		case 0x04: // if
			if len(ctrl) == 0 {
				l.Entries = l.Entries[:0]
				return false
			}
			top := ctrl[len(ctrl)-1]
			ctrl = ctrl[:len(ctrl)-1]
			enclosingExitMask = top.prevExitOr
			if top.hasElse {
				live |= top.elseLive
			} else {
				live |= top.afterLive
			}
		case 0x02: // block
			if len(ctrl) == 0 {
				l.Entries = l.Entries[:0]
				return false
			}
			top := ctrl[len(ctrl)-1]
			ctrl = ctrl[:len(ctrl)-1]
			enclosingExitMask = top.prevExitOr
		case 0x03: // loop
			if len(ctrl) == 0 || !ctrl[len(ctrl)-1].isLoop {
				l.Entries = l.Entries[:0]
				return false
			}
			top := ctrl[len(ctrl)-1]
			ctrl = ctrl[:len(ctrl)-1]
			// Any local read inside the loop or live at an exit may be live on entry.
			live |= top.loopMask
			activeLoopReadMask = top.prevLoopOr
			enclosingExitMask = top.prevExitOr
		case 0x00, 0x0F, 0x12, 0x13, 0x15: // unreachable, return, return_call*
			live = 0
		case 0x0C: // br L
			idx := len(ctrl) - 1 - int(o.imm)
			if idx < 0 {
				l.Entries = l.Entries[:0]
				return false
			}
			live = ctrl[idx].afterLive
		case 0x0D, 0xD5, 0xD6: // br_if, br_on_null, br_on_non_null, br_on_cast*
			idx := len(ctrl) - 1 - int(o.imm)
			if idx < 0 {
				l.Entries = l.Entries[:0]
				return false
			}
			live |= ctrl[idx].afterLive
		case 0x0E: // br_table
			var u uint64
			for j := uint32(0); j < o.tabCount; j++ {
				idx := len(ctrl) - 1 - int(l.brTargets[o.tabStart+j])
				if idx < 0 {
					l.Entries = l.Entries[:0]
					return false
				}
				u |= ctrl[idx].afterLive
			}
			live = u
		case 0x10, 0x11, 0x14: // call, call_indirect, call_ref
			l.Entries = append(l.Entries, T1LiveEntry{Off: o.off, Live: live | activeLoopReadMask | conservativeMask})
		case 0x20: // local.get
			if o.imm < 64 {
				live |= 1 << o.imm
			}
		case 0x21, 0x22: // local.set, local.tee
			if o.imm < 64 {
				live &^= 1 << o.imm
			}
		}
	}
	l.LiveAtEntry = live | conservativeMask
	l.Valid = true
	return true
}

// IsDeadAfter reports whether local x is provably dead immediately after the
// instruction at bytecode offset off (relative to function body start).
// Returns false conservatively when liveness is unavailable or off was not recorded.
func (l *T1LocalLiveness) IsDeadAfter(off uint32, x int) bool {
	if !l.Valid || x < 0 || x >= 64 {
		return false
	}
	entries := l.Entries
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].Off > off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(entries) && entries[lo].Off == off {
		return entries[lo].Live&(1<<uint(x)) == 0
	}
	return false
}

// IsDeadAtEntry reports whether local x is provably dead at function entry
// (overwritten before any read on every path, or never read at all).
func (l *T1LocalLiveness) IsDeadAtEntry(x int) bool {
	if !l.Valid || x < 0 || x >= 64 {
		return false
	}
	return l.LiveAtEntry&(1<<uint(x)) == 0
}
