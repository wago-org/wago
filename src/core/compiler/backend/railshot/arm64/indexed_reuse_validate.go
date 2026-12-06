// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"errors"
)

// errIndexedReuseTarget reports that an omitted X16 address computation was
// later found to be entered by a branch, jump-table case, or landing pad whose
// predecessor never established X16. compileFunc retries without the reuse.
var errIndexedReuseTarget = errors.New("arm64: indexed-base reuse window contains a branch target")

// reuseDataRange marks non-instruction bytes (jump tables, literal data, plugin
// payloads). Jump-table words are signed offsets from the table start.
type reuseDataRange struct {
	start, end int
	jump       bool
}
