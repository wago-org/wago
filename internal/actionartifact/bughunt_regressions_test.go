// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package actionartifact

import "testing"

func TestDefaultHTTPClientsAreReused(t *testing.T) {
	if apiClient(Config{}) != apiClient(Config{}) {
		t.Fatal("apiClient(Config{}) allocated a new transport/client instead of reusing defaultAPIClient")
	}
	if downloadClient(Config{}) != downloadClient(Config{}) {
		t.Fatal("downloadClient(Config{}) allocated a new transport/client instead of reusing defaultDownloadClient")
	}
}
