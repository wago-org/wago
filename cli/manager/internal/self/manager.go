// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Package self owns manager updates and uninstall cleanup.
package self

import (
	"context"
	"io"

	"github.com/wago-org/wago/internal/wagopaths"
)

func ExecutablePath() string {
	return selfExecutablePath()
}

func Update(current, executable string, force bool) {
	selfUpdate(current, executable, force)
}

func UpdateContext(ctx context.Context, current, executable string, force bool) {
	selfUpdateChannelContext(ctx, current, "", executable, force)
}

func UpdateChannelContext(ctx context.Context, current, channel, executable string, force bool) {
	selfUpdateChannelContext(ctx, current, channel, executable, force)
}

func RequestedMode(value string, yes bool) (Mode, bool) {
	return requestedSelfUninstallMode(value, yes)
}

func Uninstall(dirs wagopaths.Dirs, executable string, mode Mode, yes bool, in io.Reader, out io.Writer) {
	selfUninstall(dirs, executable, mode, yes, in, out)
}
