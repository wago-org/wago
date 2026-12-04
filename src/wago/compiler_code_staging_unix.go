// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build ((arm64 && darwin) || (linux && (amd64 || arm64 || riscv64))) && (!tinygo || (arm64 && (gc.conservative || gc.precise)))

package wago

import coreruntime "github.com/wago-org/wago/src/core/runtime"

// Deferred code storage and executable mappings share automatic ownership.
// Wago's hosted ARM64 TinyGo builds use the block-based collectors.
const compilerCodeStaging = true

type compilerCodeStage struct {
	codeStaging []byte
}

func (c *Compiled) retainCodeStaging(mapping []byte) {
	c.ensureCompileIndexes().codeStaging = mapping
}

func (c *Compiled) releaseCodeStagingLocked() error {
	indexes := c.loadCompileIndexes()
	if indexes == nil || indexes.codeStaging == nil {
		return nil
	}
	if err := coreruntime.Unmap(indexes.codeStaging); err != nil {
		return err
	}
	indexes.codeStaging = nil
	return nil
}

func (c *Compiled) stagingCodeMapping() []byte {
	if indexes := c.loadCompileIndexes(); indexes != nil {
		return indexes.codeStaging
	}
	return nil
}

func (c *Compiled) takeCodeStagingLocked() []byte {
	if indexes := c.loadCompileIndexes(); indexes != nil {
		mem := indexes.codeStaging
		indexes.codeStaging = nil
		return mem
	}
	return nil
}
