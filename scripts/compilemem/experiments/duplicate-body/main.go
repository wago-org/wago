// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// duplicate-body counts exact source-body and signature repetitions within
// modules. It is a coverage diagnostic, not a compilation benchmark.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

type workload struct {
	ID       string `json:"id"`
	Artifact string `json:"artifact"`
	SHA256   string `json:"sha256"`
}

type census struct {
	ID             string `json:"id"`
	Functions      int    `json:"functions"`
	BodyBytes      int    `json:"body_bytes"`
	DuplicateFuncs int    `json:"duplicate_functions"`
	DuplicateBytes int    `json:"duplicate_bytes"`
}

// Same source and signature are necessary, but not sufficient, for reusing a
// compiled body: entries, options, relocations, and metadata also matter.
func countDuplicates(m *wasm.Module) (result census, err error) {
	seen := make(map[[32]byte]struct{})
	for i, function := range m.Code {
		typ, ok := m.LocalFuncType(i)
		if !ok {
			return result, fmt.Errorf("function %d has no type", i)
		}
		hash := sha256.New()
		fmt.Fprintf(hash, "%#v\x00%#v\x00", typ, function.Locals.Runs)
		_, _ = hash.Write(function.BodyBytes)
		var key [32]byte
		copy(key[:], hash.Sum(nil))
		result.Functions++
		result.BodyBytes += len(function.BodyBytes)
		if _, ok := seen[key]; ok {
			result.DuplicateFuncs++
			result.DuplicateBytes += len(function.BodyBytes)
		}
		seen[key] = struct{}{}
	}
	return result, nil
}

func run(manifest string) error {
	data, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	var workloads []workload
	if err := json.Unmarshal(data, &workloads); err != nil {
		return err
	}
	output := json.NewEncoder(os.Stdout)
	for _, work := range workloads {
		path := work.Artifact
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(manifest), path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("%s: %w", work.ID, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != work.SHA256 {
			return fmt.Errorf("%s: artifact SHA-256 mismatch", work.ID)
		}
		module, err := wasm.DecodeModuleForValidationWithFeatures(data, wasm.ValidationFeatures{MultiMemory: true})
		if err != nil {
			return fmt.Errorf("%s: %w", work.ID, err)
		}
		result, err := countDuplicates(module)
		if err != nil {
			return fmt.Errorf("%s: %w", work.ID, err)
		}
		result.ID = work.ID
		if err := output.Encode(result); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: duplicate-body manifest.json")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
