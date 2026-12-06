// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) privateLocalConstant(x uint32) (storage, bool) {
	for i := 0; i < int(f.privateLocalConstN); i++ {
		c := f.privateLocalConsts[i]
		if c.local == x {
			return storage{kind: stConst, typ: c.typ, cval: c.bits}, true
		}
	}
	return storage{}, false
}

// The proof excludes every local written inside a loop. Outside loops, any
// definition ends the fact for later source reads, including definitions in
// another control arm. Entry-level constant assignments can establish it anew.
func (f *fn) invalidatePrivateLocalConstant(local int) {
	for i := 0; i < int(f.privateLocalConstN); i++ {
		if f.privateLocalConsts[i].local == uint32(local) {
			f.privateLocalConstN--
			f.privateLocalConsts[i] = f.privateLocalConsts[f.privateLocalConstN]
			return
		}
	}
}
