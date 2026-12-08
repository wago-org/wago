// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

// Control and helper opcodes end the proof even when they emit no native word.
// Every admitted native word is independently checked before forwarding.
var frameForwardOpcodes = [4]uint64{
	1<<0x01 | 3<<0x1a | 31<<0x20 | ((1<<23)-1)<<0x28,
	^uint64(1),
	^uint64(0),
	31,
}
