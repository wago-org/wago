// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

func (fn *WasmFunc) tryBeginFastInvocation() bool {
	in := fn.in
	if in.rt != nil || fn.directGate == nil || fn.directGate.state.shared != &in.invocationState.word ||
		!in.invocationState.word.CompareAndSwap(0, instanceFastAdmission) {
		return false
	}
	if in.guestStorageBorrowed() || !in.preparedFastStateValid() {
		in.endFastInvocation(in.pluginState.Load())
		return false
	}
	return true
}

func (in *Instance) endFastInvocation(state *instancePluginState) {
	if !in.invocationState.word.CompareAndSwap(instanceFastAdmission, 0) {
		in.endFastInvocationSlow(state)
	}
}
