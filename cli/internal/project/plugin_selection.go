// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package project

import "encoding/json"

// PluginSelection is the authority-bearing handoff from a strict lockfile to
// the explicitly linked provider catalog. It intentionally has no ordering
// overrides; dependencies and Contracts determine the complete plan.
type PluginSelection struct {
	ID               string            `json:"id"`
	DefinitionDigest string            `json:"definitionDigest"`
	Direct           bool              `json:"direct"`
	Dependencies     map[string]string `json:"dependencies"`
	Grants           []AuthorityGrant  `json:"grants"`
	Contracts        []ContractBinding `json:"contracts"`
	Config           json.RawMessage   `json:"config"`
}
