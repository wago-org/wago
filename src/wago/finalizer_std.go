// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !tinygo || wago_tinygo_finalizers

package wago

import goruntime "runtime"

func setCompiledFinalizer(c *Compiled, fn func(*Compiled)) {
	if fn == nil {
		goruntime.SetFinalizer(c, nil)
		return
	}
	goruntime.SetFinalizer(c, fn)
}
