// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wagopaths

import "testing"

func TestFishCompletionPathRejectsRelativeXDGConfigHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "relative/config")
	if path, err := FishCompletionPath(); err == nil {
		t.Fatalf("FishCompletionPath accepted relative XDG_CONFIG_HOME: %q", path)
	}
}
