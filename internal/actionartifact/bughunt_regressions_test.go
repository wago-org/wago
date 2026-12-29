// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package actionartifact

import "testing"

func TestDefaultHTTPClientsAreReused(t *testing.T) {
	a1, a2 := apiClient(Config{}), apiClient(Config{})
	if a1 != a2 {
		t.Fatal("apiClient(Config{}) allocated a new transport/client instead of reusing defaultAPIClient")
	}
	d1, d2 := downloadClient(Config{}), downloadClient(Config{})
	if d1 != d2 {
		t.Fatal("downloadClient(Config{}) allocated a new transport/client instead of reusing defaultDownloadClient")
	}
}
