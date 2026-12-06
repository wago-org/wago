// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import "github.com/wago-org/wago/src/core/compiler/wasm"

var pureIntegerIfSelectEnabled = true

type pureIntegerIfPlan struct {
	arms  [2]wasm.Reader
	stops [2]int
	end   int
}

// Relinking retains arena IDs, deferred-node counts and all child relationships.
// Allocation while building the arms may already have condensed this root.
func (s *stack) moveValentBlockToTop(rootID nodeID) {
	if rootID == s.head.prev {
		return
	}
	root := s.node(rootID)
	first := s.baseOfValentBlock(root)
	firstID, before, after, last := s.prev(first).next, first.prev, root.next, s.head.prev
	s.node(before).next, s.node(after).prev = after, before
	first.prev, s.node(last).next = last, firstID
	root.next, s.head.prev = sentinelNodeID, rootID
}
