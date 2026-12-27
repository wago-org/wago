// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build amd64

package amd64

func (f *fn) recordGCOpcodeBytes(sub uint32, n int) {
	if n <= 0 || !diagnosticsEnabled || f.stats == nil {
		return
	}
	f.stats.GCCodeBytes.RecordOpcodeBytes(sub, n, false, f.gcOpcodeBarrier)
}
