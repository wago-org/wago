// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

import "fmt"

const (
	defaultThroughputHeapBytes  = 16 << 20
	defaultThroughputPageBytes  = 64 << 10
	defaultThroughputClassLimit = 32 << 10
	defaultThroughputCardBytes  = 128
	defaultTenuringThreshold    = 2
)

// ValidateConfig rejects unsupported collector-profile combinations without
// allocating heap backing storage.
func ValidateConfig(cfg Config) error {
	_, err := normalizeConfig(cfg)
	return err
}

func normalizeConfig(cfg Config) (Config, error) {
	switch cfg.Profile {
	case ProfileSluice, ProfileDredge, ProfileBump:
		if cfg.StressNurseryBytes != 0 {
			cfg.NurseryBytes = cfg.StressNurseryBytes
		}
		return cfg, nil
	default:
		return cfg, fmt.Errorf("gc: unsupported profile %d", cfg.Profile)
	}
}
