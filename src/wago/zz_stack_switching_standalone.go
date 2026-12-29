// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build wago_standalone

package wago

import (
	"context"
	"errors"
)

type stackSwitchingModule struct{}

type stackSwitchingInstance struct{}

func (*stackSwitchingModule) instantiate(resolvedImports) (*stackSwitchingInstance, error) {
	return nil, errors.New("wago: stack switching is unavailable in standalone builds")
}

func (*stackSwitchingInstance) invoke(context.Context, string, []uint64) ([]uint64, error) {
	return nil, errors.New("wago: stack switching is unavailable in standalone builds")
}

func (*stackSwitchingInstance) close() {}
