// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package optimization

import "testing"

func TestAllEnabledSelectionEnabledRespectsCatalogAndDefaults(t *testing.T) {
	sel := AllEnabledSelection()
	if !sel.Enabled("reg-abi") {
		t.Fatal("AllEnabledSelection().Enabled(\"reg-abi\") = false, want true")
	}
	if sel.Enabled("does-not-exist") {
		t.Fatal("AllEnabledSelection().Enabled(\"does-not-exist\") = true, want false")
	}
	if sel.Enabled("bmi2-rorx") {
		t.Fatal("AllEnabledSelection().Enabled(\"bmi2-rorx\") = true, want false for defaultOff option")
	}

	bindings, _, _ := testBindings(t, "amd64", false)
	regABI := bindings.Option("reg-abi")
	bmi2 := bindings.Option("bmi2-rorx")
	if !sel.EnabledOption(regABI) || !sel.EnabledResolvedOption(regABI) {
		t.Fatal("AllEnabledSelection disabled default-on option reg-abi")
	}
	if sel.EnabledOption(bmi2) || sel.EnabledResolvedOption(bmi2) {
		t.Fatal("AllEnabledSelection enabled defaultOff option bmi2-rorx")
	}

	// Zero-value (unresolved) Option remains enabled on the startup fast path.
	var unresolved Option
	if !sel.EnabledOption(unresolved) || !sel.EnabledResolvedOption(unresolved) {
		t.Fatal("AllEnabledSelection disabled unresolved startup option")
	}

	// Explicit override can still enable defaultOff option.
	explicit, err := bindings.ResolveSnapshot(map[string]bool{"bmi2-rorx": true}, Snapshot{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !explicit.Enabled("bmi2-rorx") || !explicit.EnabledOption(bmi2) || !explicit.EnabledResolvedOption(bmi2) {
		t.Fatal("explicit override failed to enable bmi2-rorx")
	}
}
