// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package gc

// ArrayPayloadView is a zero-copy view of one live array payload.
type ArrayPayloadView struct {
	Storage StorageKind
	Length  uint32
	Bytes   []byte
}

func (c *Collector) ArrayPayload(ref Ref) (ArrayPayloadView, error) {
	return c.v6ArrayPayload(ref)
}
