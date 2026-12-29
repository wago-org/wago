// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64 && !tinygo && !wago_profile

package arm64

import (
	"encoding/binary"
	"fmt"
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"os"
	"time"
)

var sharedScalarEnabled = true

func init() {
	if hasWagoEnv {
		sharedScalarEnabled = os.Getenv("WAGO_SHARED_SCALAR") != "0"
	}
}

var scalarRegisterOrder = func() []uint8 {
	r := make([]uint8, len(gpAlloc))
	for i, v := range gpAlloc {
		r[i] = uint8(v)
	}
	return r
}()

func (f *zT1Fn) admitScalar(c *wasm.Func) shared.ScalarSummary {
	if !sharedScalarEnabled || f.nLocals > 256 || f.moduleEH || f.gcFrameRoots != nil || len(f.gcTypeLayouts) != 0 || len(f.customInstructions) != 0 {
		return shared.ScalarSummary{}
	}
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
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
func (f *zT1Fn) scalarBody() error {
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
func (f *zT1Fn) Registers() ([]uint8, uint64) {
	return scalarRegisterOrder, uint64(f.reserved.union(f.pinned))
}
func (f *zT1Fn) ParameterRegister(local int) (uint8, bool) {
	// Compact headers are used only by register-ABI entries. Admission already
	// excludes calls, effects and noninteger parameters. No target local pin
	// owns these registers: CompileScalar becomes their sole allocator.
	if f.compactFrameHeader {
		return uint8(intArgRegs[local]), true
	}
	return 0, false
}
func (f *zT1Fn) SpillOffset(slot int) int32 { return f.spillOff(slot) }
func (f *zT1Fn) Position() int              { return f.a.Len() }

func (f *zT1Fn) LocalOffset(local int) int32 { return f.localOff(local) }
func (f *zT1Fn) Constant(r uint8, v int64, w bool) {
	if w {
		f.a.MovImm64(Reg(r), uint64(v))
	} else {
		f.a.MovImm32(Reg(r), int32(v))
	}
}
func (f *zT1Fn) Move(d, s uint8, w bool) {
	if d != s {
		if w {
			f.a.MovReg64(Reg(d), Reg(s))
		} else {
			f.a.MovReg32(Reg(d), Reg(s))
		}
	}
}
func (f *zT1Fn) NormalizeI32(r uint8) { f.a.MovReg32(Reg(r), Reg(r)) }
func (f *zT1Fn) Load(r uint8, off int32, w bool) {
	f.scalarFrameUsed = true
	if w {
		f.ld64(Reg(r), SP, off)
	} else {
		f.ld32(Reg(r), SP, off)
	}
}
func (f *zT1Fn) Store(off int32, r uint8, w bool) {
	f.scalarFrameUsed = true
	if w {
		f.st64(SP, off, Reg(r))
	} else {
		f.st32(SP, off, Reg(r))
	}
}
func (f *zT1Fn) Clobbers(op shared.IntOp) uint64 { return 0 }
func (f *zT1Fn) Operand(op shared.IntOp, w bool, o shared.ScalarOperand) bool {
	return o.Kind == shared.ScalarRegister || o.Kind == shared.ScalarConstant && (op == shared.IntAdd || op == shared.IntSub) && o.Constant >= 0 && o.Constant < 4096
}
func scalarCondition(op shared.IntOp) Cond {
	return []Cond{condE, condNE, condL, condB, condG, condA, condLE, condBE, condGE, condAE}[op-shared.IntEq]
}
func (f *zT1Fn) scalarCmp(w bool, l Reg, r shared.ScalarOperand) {
	if w {
		f.a.CmpReg64(l, Reg(r.Reg))
	} else {
		f.a.CmpReg32(l, Reg(r.Reg))
	}
}
func (f *zT1Fn) Binary(op shared.IntOp, w bool, d, l uint8, r shared.ScalarOperand) {
	dst, left, right := Reg(d), Reg(l), Reg(r.Reg)
	if op >= shared.IntEq && op <= shared.IntGeU {
		f.scalarCmp(w, left, r)
		f.a.Cset32(dst, scalarCondition(op))
		return
	}
	if r.Kind == shared.ScalarConstant {
		if op == shared.IntAdd {
			if w {
				f.a.AddImm64(dst, left, uint32(r.Constant))
			} else {
				f.a.AddImm32(dst, left, uint32(r.Constant))
			}
		} else {
			if w {
				f.a.SubImm64(dst, left, uint32(r.Constant))
			} else {
				f.a.SubImm32(dst, left, uint32(r.Constant))
			}
		}
		return
	}
	if w {
		switch op {
		case shared.IntAdd:
			f.a.Add64(dst, left, right)
		case shared.IntSub:
			f.a.Sub64(dst, left, right)
		case shared.IntMul:
			f.a.Mul64(dst, left, right)
		case shared.IntAnd:
			f.a.And64(dst, left, right)
		case shared.IntOr:
			f.a.Orr64(dst, left, right)
		case shared.IntXor:
			f.a.Eor64(dst, left, right)
		case shared.IntShl:
			f.a.Lslv64(dst, left, right)
		case shared.IntShrS:
			f.a.Asrv64(dst, left, right)
		case shared.IntShrU:
			f.a.Lsrv64(dst, left, right)
		}
	} else {
		switch op {
		case shared.IntAdd:
			f.a.Add32(dst, left, right)
		case shared.IntSub:
			f.a.Sub32(dst, left, right)
		case shared.IntMul:
			f.a.Mul32(dst, left, right)
		case shared.IntAnd:
			f.a.And32(dst, left, right)
		case shared.IntOr:
			f.a.Orr32(dst, left, right)
		case shared.IntXor:
			f.a.Eor32(dst, left, right)
		case shared.IntShl:
			f.a.Lslv32(dst, left, right)
		case shared.IntShrS:
			f.a.Asrv32(dst, left, right)
		case shared.IntShrU:
			f.a.Lsrv32(dst, left, right)
		}
	}
}
func (f *zT1Fn) BranchZero(r uint8) int { return f.a.Cbz32(Reg(r)) }
func (f *zT1Fn) BranchCompare(op shared.IntOp, w bool, l uint8, r shared.ScalarOperand) int {
	f.scalarCmp(w, Reg(l), r)
	return f.a.Bcond(scalarCondition(op) ^ 1)
}
func (f *zT1Fn) Jump() int { return f.a.Branch() }
func (f *zT1Fn) Patch(site, pos int) error {
	var ok bool
	op := binary.LittleEndian.Uint32(f.a.B[site:])
	if op&0xfc000000 == 0x14000000 {
		ok = f.a.PatchBranch26(site, pos)
	} else {
		ok = f.a.PatchBranch19(site, pos)
	}
	if !ok {
		return fmt.Errorf("arm64: scalar branch displacement exceeds instruction range")
	}
	return nil
}
func (f *zT1Fn) Return(r uint8, w bool, slots int) {
	if f.singleRegResult {
		f.Move(uint8(X0), r, w)
	} else {
		f.Store(f.spillOff(0), r, true)
		if f.maxSpill < 1 {
			f.maxSpill = 1
		}
	}
}

func (f *zT1Fn) ScaledAdd(wide bool, d, l, r, shift uint8) bool {
	// Shared width is is64; the encoder's final argument selects W registers.
	f.a.AddShifted(Reg(d), Reg(l), Reg(r), shift, !wide)
	return true
}
