// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !linux || wago_standalone

package wago

//go:noinline
func coldValidateCompiledHook(b *instanceBuilder) error {
	return b.validateCompiled()
}

//go:noinline
func coldInstantiateFullHook(b *instanceBuilder, mappingOwner *Compiled, cleanup *instanceConstructionCleanup, target *Instance) (*Instance, error) {
	return (&zColdInstBuilder{b}).instantiateFull(mappingOwner, cleanup, target)
}

//go:noinline
func coldStackSwitchInstHook(ss *stackSwitchingModule, imports resolvedImports) (*stackSwitchingInstance, error) {
	return ss.instantiate(imports)
}
