// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) tryPureSelectSinkGuard(a, b, cond *elem, x int, dest Reg, wide bool) bool {
	if !f.opt(optSelectSinkPureGuard) || len(f.customInstructions) != 0 || (!a.isDeferred() && !b.isDeferred()) || x < f.nParams || (wide && f.gcFrameLocal(x)) || (!wide && !f.canonicalI32Local(x)) || f.usesCalls || f.intervalControl && f.intervalActive != 0 || (!isFusableCondition(cond) && rootMachineType(cond) != mtI32) {
		return false
	}
	keepsDest := func(e *elem) bool {
		return e.elemKind() == ekValue && e.st.kind == stLocalReg && e.st.index() == x && e.st.reg == dest
	}
	work, keep := a, b
	skipTrue := false
	if !keepsDest(b) || !a.isDeferred() {
		if !keepsDest(a) || !b.isDeferred() {
			return false
		}
		work, keep = b, a
		skipTrue = true
	}
	cost, ok := pureSelectSinkCost(f.s, work, 5)
	if !ok || cost < 5 {
		return false
	}
	if f.s.prev(f.s.baseOfValentBlock(a)) != f.s.head {
		f.flushBelow(a)
	} else {
		f.invalidateGlobalsCache()
		f.invalidateBoundsCert()
	}
	f.invalidateStoreForward()
	cc := condNE
	if isFusableCondition(cond) {
		cc = f.condenseToFlags(cond)
	} else {
		// The condition still executes unconditionally, including any load or
		// trap it contains. Only the proven pure integer arm moves past it.
		condition, owned := f.materializeRead(cond)
		f.a.CmpImm32(condition, 0)
		if owned {
			f.release(condition)
		}
		f.erase(cond)
	}
	skipCond := invertCond(cc)
	if skipTrue {
		skipCond = cc
	}
	skip := f.a.Bcond(skipCond)

	f.condenseInto(work, dest)
	f.release(dest)
	f.erase(work)
	f.erase(keep)
	f.patchBranch19(skip, f.a.Len())
	f.invalidateGlobalsCache()
	f.invalidateStoreForward()
	f.invalidateBoundsCert()
	f.stats.peep("select-sink-pure-guard")
	return true
}
