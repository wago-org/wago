// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"os"
	"syscall"
)

var hasWagoEnv = detectWagoEnv()

func detectWagoEnv() bool {
	for _, kv := range syscall.Environ() {
		if len(kv) >= 5 && kv[0] == 'W' && kv[1] == 'A' && kv[2] == 'G' && kv[3] == 'O' && kv[4] == '_' {
			return true
		}
	}
	return false
}

// preparedCallEnabled keeps instance-owned memory on the bind-once trap-cell
// path. WAGO_PREPARED_CALL=0 restores per-entry trap clearing/rebinding for A/B.
var preparedCallEnabled = true

// directPreparedCallEnabled lets Invoke bypass the bounds-mode/ownership router
// once instantiation has already proved the common instance-owned prepared path.
// WAGO_DIRECT_PREPARED=0 restores routing through callNative for clean A/B.
var directPreparedCallEnabled = true

// preparedScalarFastEnabled selects the bounded scalar WasmFunc path.
// WAGO_PREPARED_SCALAR_FAST=0 restores generic slot marshaling for same-binary
// benchmark comparisons.
var preparedScalarFastEnabled = true

// preparedPrivateEntryEnabled lets a WasmFunc with a private,
// already-bound native context bypass the process-wide rebinding lease.
// WAGO_PREPARED_PRIVATE_ENTRY=0 restores the ordinary entry path for A/B.
var preparedPrivateEntryEnabled = true

// preparedIsolatedEntryEnabled lets a prepared scalar call whose instance has
// no host-visible native state enter its instance-owned Engine without taking
// the process-wide native execution lease. WAGO_PREPARED_ISOLATED_ENTRY=0
// restores the serialized private entry for A/B.
var preparedIsolatedEntryEnabled = true

// invokePrivateEntryEnabled lets the bounded scalar Instance.Invoke path reuse
// the same already-bound private entry as WasmFunc. Export resolution
// remains in Invoke; WAGO_INVOKE_PRIVATE_ENTRY=0 restores the general entry.
var invokePrivateEntryEnabled = true

// preparedDirectIntEnabled selects register-ABI entry for adapter-free integer
// scalar leaves. WAGO_PREPARED_DIRECT_INT=0 restores the wrapper adapter.
var preparedDirectIntEnabled = true

// preparedIntCallBlockEnabled reuses a per-handle call block for compiler-
// bounded entries. ARM64 enables it by default; AMD64's value-argument thunk is
// faster on the native Ryzen gate. An explicit 0/1 overrides the architecture
// default for measurement and rollback.
var preparedIntCallBlockEnabled = preparedIntCallBlockDefault

func preparedIntCallBlockSetting() bool {
	if value, ok := os.LookupEnv("WAGO_PREPARED_INT_CALL_BLOCK"); ok {
		return value != "0"
	}
	return preparedIntCallBlockDefault
}

func init() {
	if hasWagoEnv {
		applyWagoEnvOverrides()
	}
}

//go:noinline
func applyWagoEnvOverrides() {
	preparedCallEnabled = os.Getenv("WAGO_PREPARED_CALL") != "0"
	directPreparedCallEnabled = os.Getenv("WAGO_DIRECT_PREPARED") != "0"
	preparedScalarFastEnabled = os.Getenv("WAGO_PREPARED_SCALAR_FAST") != "0"
	preparedPrivateEntryEnabled = preparedCallEnabled && os.Getenv("WAGO_PREPARED_PRIVATE_ENTRY") != "0"
	preparedIsolatedEntryEnabled = os.Getenv("WAGO_PREPARED_ISOLATED_ENTRY") != "0"
	invokePrivateEntryEnabled = preparedCallEnabled && os.Getenv("WAGO_INVOKE_PRIVATE_ENTRY") != "0"
	preparedDirectIntEnabled = os.Getenv("WAGO_PREPARED_DIRECT_INT") != "0"
	if value, ok := os.LookupEnv("WAGO_PREPARED_INT_CALL_BLOCK"); ok {
		preparedIntCallBlockEnabled = value != "0"
	}
	armIntegerNumericEnabled = os.Getenv("WAGO_ARM64_INTEGER_HOST") != "0"
	armDetachedNumericEnabled = os.Getenv("WAGO_ARM64_DETACHED_NUMERIC") != "0"
	detachedNumericHostEnabled = os.Getenv("WAGO_DETACHED_NUMERIC_HOST") != "0"
	privateNumericLiveRouteEnabled = os.Getenv("WAGO_PRIVATE_NUMERIC_LIVE_ROUTE") != "0"
	integerNumericHostEnabled = os.Getenv("WAGO_INTEGER_NUMERIC_HOST") != "0"
	directIntegerI32Enabled = os.Getenv("WAGO_DIRECT_INTEGER_I32") != "0"
	armPrivateNumericSessionEnabled = os.Getenv("WAGO_ARM64_PRIVATE_SESSION") != "0"
	privateNumericSessionEnabled = os.Getenv("WAGO_PRIVATE_NUMERIC_SESSION") != "0"
	smallTypedEntryEnabled = os.Getenv("WAGO_SMALL_TYPED_ENTRY") != "0"
}
