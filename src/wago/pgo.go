// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	sha256 "github.com/wago-org/wago/internal/sha256lite"
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// PGOProfile holds offline profile-guided optimization weights for a Wasm
// module. Supplying a PGOProfile via RuntimeConfig.WithPGOProfile directs
// Railshot tier routing to prioritize hot functions for full Tier 3 SSA while
// keeping cold functions on fast Tier 1 Valent Blocks.
type PGOProfile struct {
	Version      uint32
	ModuleSHA256 string
	FuncWeights  map[uint32]uint64 // local function index -> hotness weight
	NameWeights  map[string]uint64 // export or name-section name -> hotness weight
}

// ParsePGOProfile decodes a JSON-encoded offline PGOProfile without pulling
// reflection-based encoding/json into standalone or TinyGo binaries.
func ParsePGOProfile(data []byte) (*PGOProfile, error) {
	sc := pgoScanner{s: string(data)}
	sc.skipWS()
	if !sc.consumeByte('{') {
		return nil, fmt.Errorf("pgo: invalid profile JSON: expected object")
	}
	p := &PGOProfile{}
	sc.skipWS()
	if !sc.consumeByte('}') {
		for {
			key, err := sc.readString()
			if err != nil {
				return nil, fmt.Errorf("pgo: invalid profile JSON: %w", err)
			}
			sc.skipWS()
			if !sc.consumeByte(':') {
				return nil, fmt.Errorf("pgo: invalid profile JSON: expected colon after %q", key)
			}
			sc.skipWS()
			switch key {
			case "version":
				v, err := sc.readUint()
				if err != nil {
					return nil, fmt.Errorf("pgo: invalid version: %w", err)
				}
				if v > 1 {
					return nil, fmt.Errorf("pgo: unsupported profile version %d", v)
				}
				p.Version = uint32(v)
			case "module_sha256":
				v, err := sc.readString()
				if err != nil {
					return nil, fmt.Errorf("pgo: invalid module_sha256: %w", err)
				}
				p.ModuleSHA256 = v
			case "func_weights":
				m, err := sc.readUintMap()
				if err != nil {
					return nil, fmt.Errorf("pgo: invalid func_weights: %w", err)
				}
				p.FuncWeights = make(map[uint32]uint64, len(m))
				for k, v := range m {
					idx, err := strconv.ParseUint(k, 10, 32)
					if err != nil {
						return nil, fmt.Errorf("pgo: invalid func index %q: %w", k, err)
					}
					p.FuncWeights[uint32(idx)] = v
				}
			case "name_weights":
				m, err := sc.readUintMap()
				if err != nil {
					return nil, fmt.Errorf("pgo: invalid name_weights: %w", err)
				}
				p.NameWeights = m
			default:
				if err := sc.skipValue(); err != nil {
					return nil, fmt.Errorf("pgo: invalid field %q: %w", key, err)
				}
			}
			sc.skipWS()
			if sc.consumeByte(',') {
				sc.skipWS()
				continue
			}
			if sc.consumeByte('}') {
				break
			}
			return nil, fmt.Errorf("pgo: invalid profile JSON: expected comma or closing brace")
		}
	}
	if p.Version == 0 {
		p.Version = 1
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("pgo: unsupported profile version %d", p.Version)
	}
	return p, nil
}

type pgoScanner struct {
	s string
	i int
}

func (sc *pgoScanner) skipWS() {
	for sc.i < len(sc.s) {
		switch sc.s[sc.i] {
		case ' ', '\t', '\r', '\n':
			sc.i++
		default:
			return
		}
	}
}

func (sc *pgoScanner) consumeByte(b byte) bool {
	if sc.i < len(sc.s) && sc.s[sc.i] == b {
		sc.i++
		return true
	}
	return false
}

func (sc *pgoScanner) readString() (string, error) {
	sc.skipWS()
	if !sc.consumeByte('"') {
		return "", fmt.Errorf("expected string")
	}
	start := sc.i
	var sb strings.Builder
	escaped := false
	for sc.i < len(sc.s) {
		c := sc.s[sc.i]
		sc.i++
		if c == '"' {
			if !escaped {
				return sc.s[start : sc.i-1], nil
			}
			return sb.String(), nil
		}
		if c == '\\' {
			if !escaped {
				sb.WriteString(sc.s[start : sc.i-1])
				escaped = true
			}
			if sc.i >= len(sc.s) {
				return "", fmt.Errorf("unterminated escape")
			}
			esc := sc.s[sc.i]
			sc.i++
			switch esc {
			case '"', '\\', '/':
				sb.WriteByte(esc)
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 't':
				sb.WriteByte('\t')
			default:
				sb.WriteByte(esc)
			}
			continue
		}
		if escaped {
			sb.WriteByte(c)
		}
	}
	return "", fmt.Errorf("unterminated string")
}

func (sc *pgoScanner) readUint() (uint64, error) {
	sc.skipWS()
	start := sc.i
	for sc.i < len(sc.s) && sc.s[sc.i] >= '0' && sc.s[sc.i] <= '9' {
		sc.i++
	}
	if sc.i == start {
		return 0, fmt.Errorf("expected unsigned integer")
	}
	return strconv.ParseUint(sc.s[start:sc.i], 10, 64)
}

func (sc *pgoScanner) readUintMap() (map[string]uint64, error) {
	sc.skipWS()
	if strings.HasPrefix(sc.s[sc.i:], "null") {
		sc.i += 4
		return nil, nil
	}
	if !sc.consumeByte('{') {
		return nil, fmt.Errorf("expected object")
	}
	out := make(map[string]uint64)
	sc.skipWS()
	if sc.consumeByte('}') {
		return out, nil
	}
	for {
		k, err := sc.readString()
		if err != nil {
			return nil, err
		}
		sc.skipWS()
		if !sc.consumeByte(':') {
			return nil, fmt.Errorf("expected colon")
		}
		v, err := sc.readUint()
		if err != nil {
			return nil, err
		}
		out[k] = v
		sc.skipWS()
		if sc.consumeByte(',') {
			sc.skipWS()
			continue
		}
		if sc.consumeByte('}') {
			return out, nil
		}
		return nil, fmt.Errorf("expected comma or closing brace")
	}
}

func (sc *pgoScanner) skipValue() error {
	sc.skipWS()
	if sc.i >= len(sc.s) {
		return fmt.Errorf("unexpected EOF")
	}
	switch sc.s[sc.i] {
	case '"':
		_, err := sc.readString()
		return err
	case '{', '[':
		open, closeCh := sc.s[sc.i], byte('}')
		if open == '[' {
			closeCh = ']'
		}
		depth := 0
		for sc.i < len(sc.s) {
			c := sc.s[sc.i]
			if c == '"' {
				if _, err := sc.readString(); err != nil {
					return err
				}
				continue
			}
			sc.i++
			if c == open {
				depth++
			} else if c == closeCh {
				depth--
				if depth == 0 {
					return nil
				}
			}
		}
		return fmt.Errorf("unterminated compound value")
	default:
		for sc.i < len(sc.s) {
			c := sc.s[sc.i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				return nil
			}
			sc.i++
		}
		return nil
	}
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
