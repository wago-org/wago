// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package tui

import "testing"

func TestMultiSelectAllClearAndRejectRecurseIntoChildren(t *testing.T) {
	makeTree := func() *MultiSelect {
		return &MultiSelect{
			Title: "Permissions",
			Items: []SelectItem{
				{
					Label: "host.import.define",
					Children: []SelectItem{
						{Label: "plugin-a", On: true},
						{Label: "plugin-b", On: false},
					},
				},
				{Label: "Cancel", Reject: true},
			},
		}
	}

	// keyAll selects all nested children and stays selected after syncTreeState.
	m := makeTree()
	m.apply(keyAll)
	_ = m.rows()
	if !m.Items[0].On || !m.Items[0].Children[0].On || !m.Items[0].Children[1].On {
		t.Fatalf("keyAll did not select nested children: parent=%+v children=%+v", m.Items[0], m.Items[0].Children)
	}

	// Second keyAll toggles all nested children off.
	m.apply(keyAll)
	_ = m.rows()
	if m.Items[0].On || m.Items[0].Partial || m.Items[0].Children[0].On || m.Items[0].Children[1].On {
		t.Fatalf("second keyAll did not clear nested children: parent=%+v children=%+v", m.Items[0], m.Items[0].Children)
	}

	// keyClear clears nested children and stays cleared after syncTreeState.
	m = makeTree()
	m.apply(keyClear)
	_ = m.rows()
	if m.Items[0].On || m.Items[0].Partial || m.Items[0].Children[0].On || m.Items[0].Children[1].On {
		t.Fatalf("keyClear did not clear nested children: parent=%+v children=%+v", m.Items[0], m.Items[0].Children)
	}

	// rejectAll clears nested children and marks Reject row selected.
	m = makeTree()
	done, cancelled := m.apply(keyReject)
	_ = m.rows()
	if !done || cancelled || !m.Rejected() {
		t.Fatalf("keyReject result = done:%v cancelled:%v rejected:%v", done, cancelled, m.Rejected())
	}
	if m.Items[0].On || m.Items[0].Partial || m.Items[0].Children[0].On || m.Items[0].Children[1].On {
		t.Fatalf("rejectAll left nested children selected: parent=%+v children=%+v", m.Items[0], m.Items[0].Children)
	}
}
