// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean && (amd64 || arm64))

package t2

const (
	fixedTargetArch      Arch = 0
	fixedHasRegRegDisp        = false
	fixedHasRegRegDispOK      = false
)

// target returns the active Target descriptor (defaulting to TargetARM64 if nil).
func (f *Func) target() *Target {
	if f.Target != nil {
		return f.Target
	}
	return &TargetARM64
}
