// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64 && !tinygo && !wago_profile

package amd64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"os"
	"time"
)

var sharedScalarEnabled = os.Getenv("WAGO_SHARED_SCALAR") != "0"
var scalarRegisterOrder = func() []uint8 {
	r := make([]uint8, len(gpAlloc))
	for i, v := range gpAlloc {
		r[i] = uint8(v)
	}
	return r
}()

func (f *zT1Body) admitScalar(c *wasm.Func) shared.ScalarSummary {
	if !sharedScalarEnabled || f.nLocals > 256 || f.moduleEH || f.gcFrameRoots != nil || len(f.gcTypeLayouts) != 0 || len(f.customInstructions) != 0 {
		return shared.ScalarSummary{}
	}
	if profileEnabled && f.stats != nil && (f.stats.RecordSources || f.stats.RecordUnwind || f.stats.RecordAdapterUnwind) {
		return shared.ScalarSummary{}
	}
	// Scalar lowering rejects every loop. Keep its measured admission path
	// when diagnostics request it; ordinary compilation already has this proof.
	if f.hasLoop && (!diagnosticsEnabled || f.stats == nil) {
		return shared.ScalarSummary{}
	}
	begin := time.Time{}
	if diagnosticsEnabled && f.stats != nil {
		begin = time.Now()
	}
	summary := f.sc.scalar.PrepareScalarFunction(c, f.ft)
	if diagnosticsEnabled && f.stats != nil {
		f.stats.ScalarAdmissionNanos = uint64(time.Since(begin))
		f.stats.ScalarBodyBytes = len(c.BodyBytes)
		f.stats.SharedScalar = summary.Eligible
	}
	return summary
}
func (f *zT1Body) scalarBody() error {
	var widths [256]bool
	for i, t := range f.localType {
		widths[i] = t == mtI64
	}
	slots, err := f.sc.scalar.CompilePreparedScalar(f.scalarSummary, widths[:f.nLocals], f.nParams, f)
	if slots > f.maxSpill {
		f.maxSpill = slots
	}
	if diagnosticsEnabled && f.stats != nil {
		f.stats.ScalarSpills = f.sc.scalar.Spills
		f.stats.ScalarReloads = f.sc.scalar.Reloads
	}
	return err
}
func (f *zT1Body) Registers() ([]uint8, uint64) {
	return scalarRegisterOrder, uint64(f.reserved.union(f.pinned))
}

// AMD64 entry code continues to establish parameter frame homes.
func (f *zT1Body) ParameterRegister(int) (uint8, bool) { return 0, false }
func (f *zT1Body) SpillOffset(slot int) int32          { return f.spillOff(slot) }
func (f *zT1Body) Position() int                       { return f.a.Len() }

func (f *zT1Body) LocalOffset(local int) int32 { return f.localAddr(local) }
func (f *zT1Body) Constant(r uint8, v int64, wide bool) {
	if wide {
		f.a.MovImm64(Reg(r), uint64(v))
	} else {
		f.a.MovImm32(Reg(r), int32(v))
	}
}
func (f *zT1Body) Move(d, s uint8, w bool) {
	if d != s {
		if w {
			f.a.MovReg64(Reg(d), Reg(s))
		} else {
			f.a.MovRegReg32(Reg(d), Reg(s))
		}
	}
}
func (f *zT1Body) NormalizeI32(r uint8) { f.a.MovRegReg32(Reg(r), Reg(r)) }
func (f *zT1Body) Load(r uint8, off int32, w bool) {
	if w {
		f.a.Load64(Reg(r), RSP, off)
	} else {
		f.a.Load32(Reg(r), RSP, off)
	}
}
func (f *zT1Body) Store(off int32, r uint8, w bool) {
	if w {
		f.a.Store64(RSP, off, Reg(r))
	} else {
		f.a.Store32(RSP, off, Reg(r))
	}
}
func (f *zT1Body) Clobbers(op shared.IntOp) uint64 {
	if op == shared.IntShl || op == shared.IntShrS || op == shared.IntShrU {
		return 1 << RCX
	}
	return 0
}
func (f *zT1Body) Operand(op shared.IntOp, w bool, o shared.ScalarOperand) bool {
	if o.Kind == shared.ScalarRegister {
		return true
	}
	if op == shared.IntShl || op == shared.IntShrS || op == shared.IntShrU {
		return o.Kind == shared.ScalarConstant
	}
	if o.Kind == shared.ScalarFrame {
		return true
	}
	return o.Kind == shared.ScalarConstant && (!w || o.Constant == int64(int32(o.Constant)))
}
func scalarCondition(op shared.IntOp) Cond {
	return []Cond{condE, condNE, condL, condB, condG, condA, condLE, condBE, condGE, condAE}[op-shared.IntEq]
}
func (f *zT1Body) scalarCmp(op shared.IntOp, w bool, l Reg, r shared.ScalarOperand) {
	switch r.Kind {
	case shared.ScalarConstant:
		f.a.AluRI(7, l, int32(r.Constant), w)
	case shared.ScalarFrame:
		f.a.AluRM(0x3b, l, RSP, r.Offset, w)
	default:
		f.a.AluRR(0x39, l, Reg(r.Reg), w)
	}
}
func (f *zT1Body) Binary(op shared.IntOp, w bool, d, l uint8, r shared.ScalarOperand) {
	dst, left := Reg(d), Reg(l)
	if op >= shared.IntEq && op <= shared.IntGeU {
		f.scalarCmp(op, w, left, r)
		f.a.SetccReg(scalarCondition(op), dst)
		return
	}
	if op == shared.IntAdd && dst != left && r.Kind == shared.ScalarConstant {
		// A live source need not be copied before adding an immediate. Operand
		// legality already restricts wide constants to signed displacements.
		f.a.LeaDispW(dst, left, int32(r.Constant), w)
		return
	}
	f.Move(d, l, w)
	if op == shared.IntMul {
		switch r.Kind {
		case shared.ScalarConstant:
			f.a.ImulRI(dst, int32(r.Constant), w)
		case shared.ScalarFrame:
			f.a.ImulRM(dst, RSP, r.Offset, w)
		default:
			f.a.IMul(dst, Reg(r.Reg), w)
		}
		return
	}
	if op == shared.IntShl || op == shared.IntShrS || op == shared.IntShrU {
		digit := byte(4)
		if op == shared.IntShrS {
			digit = 7
		} else if op == shared.IntShrU {
			digit = 5
		}
		if r.Kind == shared.ScalarConstant {
			f.a.ShiftImm(digit, dst, byte(r.Constant), w)
		} else {
			f.Move(uint8(RCX), r.Reg, false)
			f.a.ShiftCL(digit, dst, w)
		}
		return
	}
	enc := aluTable[wOp(op)]
	switch r.Kind {
	case shared.ScalarConstant:
		f.a.AluRI(enc.digit, dst, int32(r.Constant), w)
	case shared.ScalarFrame:
		f.a.AluRM(enc.rm, dst, RSP, r.Offset, w)
	default:
		f.a.AluRR(enc.rr, dst, Reg(r.Reg), w)
	}
}
func (f *zT1Body) BranchZero(r uint8) int {
	f.a.TestSelf(Reg(r), false)
	return f.a.JccPlaceholder(condE)
}
func (f *zT1Body) BranchCompare(op shared.IntOp, w bool, l uint8, r shared.ScalarOperand) int {
	f.scalarCmp(op, w, Reg(l), r)
	return f.a.JccPlaceholder(scalarCondition(op) ^ 1)
}
func (f *zT1Body) Jump() int                 { return f.a.JmpPlaceholder() }
func (f *zT1Body) Patch(site, pos int) error { f.a.PatchRel32(site, pos); return nil }
func (f *zT1Body) Return(r uint8, w bool, slots int) {
	if f.singleRegResult {
		f.Move(uint8(RAX), r, w)
	} else {
		f.Store(f.spillOff(0), r, true)
		if f.maxSpill < 1 {
			f.maxSpill = 1
		}
	}
}

func (f *zT1Body) ScaledAdd(w bool, d, l, r, shift uint8) bool {
	f.a.LeaScaledW(Reg(d), Reg(l), Reg(r), shift, 0, w)
	return true
}
