// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_lean

package wago

func registerDWARFForCompiled(*Compiled, []byte) {}

func unregisterDWARFForCompiled(*Compiled) {}

// LookupSourceLocation resolves a Wasm code-section byte offset to a guest
// source file, line, and column. Disabled in wago_lean builds.
func (c *Compiled) LookupSourceLocation(wasmPC uint32) (file string, line int, column int, ok bool) {
	return "", 0, 0, false
}

func (c *Compiled) lookupFuncSourceLocation(localFuncIdx int) (file string, line int, column int, ok bool) {
	return "", 0, 0, false
}

func (c *Compiled) lookupTrapSourceLocation(funcIdx, bodyPC uint32) (file string, line, col int, ok bool) {
	return "", 0, 0, false
}
