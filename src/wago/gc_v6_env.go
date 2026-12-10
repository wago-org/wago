// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"os"
	"strings"

	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

var v6ZeroCollectorView gc.NativeCollectorView

func envGCProfileOverride() (gc.Profile, bool) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WAGO_GC_PROFILE")))
	switch v {
	case "epoch":
		return gc.ProfileEpoch, true
	case "immix-gt", "immixgt":
		return gc.ProfileImmixGT, true
	case "stw":
		return gc.ProfileSTW, true
	case "bump-only", "bumponly":
		return gc.ProfileBumpOnly, true
	default:
		return gc.ProfileThroughput, false
	}
}
