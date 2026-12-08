// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

const maxSumWorkLimit = 4096

type maxSumAddress struct {
	locals  [2]int
	n       int
	bias    uint32
	pointer int
	stride  uint32
}
type maxSumPlan struct {
	streams                  [2]maxSumAddress
	counter, limit, acc, dst int
	limitConst               uint32
	constantLimit            bool
	locals                   [32]shared.LoopLocal[machineType, int]
	localN                   int
}
