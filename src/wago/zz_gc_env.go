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
	"sync"

	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

type v6CompiledVariantBox struct {
	mu      sync.Mutex
	variant *Compiled
}

var v6ZeroCollectorView gc.NativeCollectorView

func envGCProfileOverride() (gc.Profile, bool) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WAGO_GC_PROFILE")))
	switch v {
	case "sluice":
		return gc.ProfileSluice, true
	case "dredge":
		return gc.ProfileDredge, true
	case "bump":
		return gc.ProfileBump, true
	default:
		return gc.ProfileSluice, false
	}
}

// resolveCompiledForGCProfile returns c directly: SLUICE (default), DREDGE, and
// BUMP all share the unified v6 cage GC ABI.
func (c *Compiled) resolveCompiledForGCProfile(profile GCProfile) (*Compiled, error) {
	return c, nil
}
