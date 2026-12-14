// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"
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
		return gc.ProfileThroughput, false
	}
}

// resolveCompiledForGCProfile enforces the compile/instantiate GC ABI contract:
//   - A v6 profile (Sluice/Dredge/Bump) requested on a legacy-compiled GC module
//     lazily compiles and caches a v6-ABI variant on c so both ARM64 and AMD64
//     work seamlessly without requiring WAGO_GC_PROFILE at Compile time.
//   - A legacy profile requested on a v6-ABI compiled module fails explicitly
//     rather than executing incompatible machine code.
func (c *Compiled) resolveCompiledForGCProfile(profile GCProfile) (*Compiled, error) {
	if c == nil || !c.requiredFeatures.IsEnabled(CoreFeatureGC) {
		return c, nil
	}
	reqProfile := profile
	if reqProfile == GCProfileThroughput {
		if p, ok := envGCProfileOverride(); ok {
			reqProfile = p
		}
	}
	wantV6 := reqProfile.IsV6Profile()
	if wantV6 == c.gcV6ABI {
		return c, nil
	}
	if !wantV6 && c.gcV6ABI {
		return nil, fmt.Errorf("wago: module was compiled for cage GC ABI; instantiate with GCProfileSluice, GCProfileDredge, or GCProfileBump")
	}
	// wantV6 && !c.gcV6ABI
	if len(c.v6SourceBytes) == 0 || c.v6CompileCfg == nil || c.v6VariantBox == nil {
		return nil, fmt.Errorf("wago: module was compiled without cage GC ABI and source bytes are unavailable; recompile with GCProfileSluice, GCProfileDredge, or GCProfileBump")
	}
	c.v6VariantBox.mu.Lock()
	defer c.v6VariantBox.mu.Unlock()
	if c.v6VariantBox.variant != nil {
		return c.v6VariantBox.variant, nil
	}
	v6Cfg := *c.v6CompileCfg
	v6Cfg.gcProfile = reqProfile
	compiled, err := Compile(&v6Cfg, c.v6SourceBytes)
	if err != nil {
		return nil, err
	}
	c.v6VariantBox.variant = compiled
	return compiled, nil
}
