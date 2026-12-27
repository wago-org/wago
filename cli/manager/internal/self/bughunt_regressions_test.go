// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package self

import "testing"

func TestIsCompletionCommandHandlesWindowsBackslashes(t *testing.T) {
	if !isCompletionCommand(`. 'C:\Users\alice\.wago\completions\wago.zsh'`) {
		t.Fatal("isCompletionCommand rejected Windows backslash completion line")
	}
	if !isCompletionCommand(`. '/home/alice/.wago/completions/wago.bash'`) {
		t.Fatal("isCompletionCommand rejected POSIX completion line")
	}
	if isCompletionCommand(`. '/home/alice/other.sh'`) {
		t.Fatal("isCompletionCommand accepted unrelated source line")
	}
}
