// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build (windows && (amd64 || arm64)) || ((linux || darwin) && (amd64 || arm64) && tinygo)

package runtime

import "fmt"

func (j *JobMemory) EnableDirtyTracking() error {
	return fmt.Errorf("runtime: hardware dirty-page tracking is unavailable on this platform")
}

func (j *JobMemory) DisableDirtyTracking() error { return nil }
func (j *JobMemory) DirtyTrackingActive() bool   { return false }
func (j *JobMemory) DirtyPages() ([]uint32, int, bool) {
	return nil, pageSize, false
}
func (j *JobMemory) ClearDirtyPages() error { return nil }
