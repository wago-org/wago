// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build linux && !wago_standalone

package wago

// Package-level instantiate hooks initialized in init() so TinyGo on ELF keeps
// full-instantiation helpers in the cold island while remaining available in
// standalone builds.
var (
	coldInstantiateFullHook  func(*instanceBuilder, *Compiled, *instanceConstructionCleanup, *Instance) (*Instance, error)
	coldStackSwitchInstHook  func(*stackSwitchingModule, resolvedImports) (*stackSwitchingInstance, error)
	coldValidateCompiledHook func(*instanceBuilder) error
)

func init() {
	coldInstantiateFullHook = dispatchColdInstantiateFull
	coldStackSwitchInstHook = dispatchColdStackSwitchInst
	coldValidateCompiledHook = dispatchColdValidateCompiled
}

//go:noinline
func dispatchColdValidateCompiled(b *instanceBuilder) error {
	return b.validateCompiled()
}

//go:noinline
func dispatchColdInstantiateFull(b *instanceBuilder, mappingOwner *Compiled, cleanup *instanceConstructionCleanup, target *Instance) (*Instance, error) {
	return (&zColdInstBuilder{b}).instantiateFull(mappingOwner, cleanup, target)
}

//go:noinline
func dispatchColdStackSwitchInst(ss *stackSwitchingModule, imports resolvedImports) (*stackSwitchingInstance, error) {
	return ss.instantiate(imports)
}
