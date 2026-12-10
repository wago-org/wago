// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !wago_standalone_no_reference_store

package wago

import (
	"math/rand/v2"
)

type runtimeReferenceStore struct {
	refStore *referenceStore
}

func (rt *Runtime) initReferenceStore() {
	rt.refStore = &referenceStore{}
}

func (rt *Runtime) references() *referenceStore {
	return rt.refStore
}

func (rt *Runtime) referencesIfInitialized() *referenceStore {
	return rt.refStore
}

func (rt *Runtime) referenceStoreEmptyForInlineClose() bool {
	return rt.refStore == nil || rt.refStore.emptyForInlineClose()
}

func randomNonzeroUint64() (uint64, error) {
	for {
		if token := rand.Uint64(); token != 0 {
			return token, nil
		}
	}
}

func closeRuntimeReferenceStore(store *referenceStore) error {
	return callShutdownSafely("reference store close", store.closeRuntime)
}
