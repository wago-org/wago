// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	sha256 "github.com/wago-org/wago/internal/sha256lite"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// PGOProfile holds offline profile-guided optimization weights for a Wasm
// module. Supplying a PGOProfile via RuntimeConfig.WithPGOProfile directs
// Railshot's tier router to prioritize hot functions for full Tier 3 SSA while
// keeping cold functions on fast Tier 1 Valent Blocks.
type PGOProfile struct {
	Version      uint32            `json:"version"`
	ModuleSHA256 string            `json:"module_sha256,omitempty"`
	FuncWeights  map[uint32]uint64 `json:"func_weights,omitempty"` // local function index -> hotness weight
	NameWeights  map[string]uint64 `json:"name_weights,omitempty"` // export or name-section name -> hotness weight
}

// ParsePGOProfile decodes a JSON-encoded offline PGOProfile.
func ParsePGOProfile(data []byte) (*PGOProfile, error) {
	var p PGOProfile
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("pgo: invalid profile JSON: %w", err)
	}
	if p.Version == 0 {
		p.Version = 1
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("pgo: unsupported profile version %d", p.Version)
	}
	return &p, nil
}

// WithPGOProfile returns a copy of RuntimeConfig that uses p to guide eager
// T1/T2/T3 tier routing during Compile. Passing nil disables PGO routing.
func (c *RuntimeConfig) WithPGOProfile(p *PGOProfile) *RuntimeConfig {
	cp := c.clone()
	cp.pgoProfile = p
	return cp
}

// resolvePGOWeights maps a PGOProfile onto dense per-local-function weights.
// If ModuleSHA256 is set on the profile and does not match wasmBytes, it
// returns nil (safely falling back to static heuristic routing).
func resolvePGOWeights(m *wasm.Module, wasmBytes []byte, p *PGOProfile) []uint64 {
	if p == nil || m == nil || len(m.Code) == 0 {
		return nil
	}
	if p.ModuleSHA256 != "" {
		sum := sha256.Sum256(wasmBytes)
		if !strings.EqualFold(strings.TrimSpace(p.ModuleSHA256), hex.EncodeToString(sum[:])) {
			return nil
		}
	}
	n := len(m.Code)
	weights := make([]uint64, n)
	any := false
	for idx, w := range p.FuncWeights {
		if w > 0 && int(idx) < n {
			weights[idx] += w
			any = true
		}
	}
	if len(p.NameWeights) > 0 {
		nImp := m.ImportedFuncCount()
		for _, exp := range m.Exports {
			if exp.Index.Kind != wasm.ExternFunc {
				continue
			}
			if w, ok := p.NameWeights[exp.Name]; ok && w > 0 {
				li := int(exp.Index.Index) - nImp
				if li >= 0 && li < n {
					weights[li] += w
					any = true
				}
			}
		}
		if m.NameSec != nil {
			for _, assoc := range m.NameSec.FunctionNames {
				if w, ok := p.NameWeights[assoc.Name]; ok && w > 0 {
					li := int(assoc.Index) - nImp
					if li >= 0 && li < n {
						weights[li] += w
						any = true
					}
				}
			}
		}
	}
	if !any {
		return nil
	}
	return weights
}
