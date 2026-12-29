// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"fmt"

	gc "github.com/wago-org/wago/src/core/runtime/gc/native"
)

// NewExternRef registers value in this runtime's reference store and returns an
// opaque, non-null WebAssembly externref token. Runtime-created instances share
// the store, so the token may cross their public and host-call boundaries.
func (rt *Runtime) NewExternRef(value any) (ExternRef, error) {
	if rt == nil || rt.references() == nil {
		return ExternRef{}, fmt.Errorf("wago: nil runtime")
	}
	operation, err := rt.beginOperation("NewExternRef", false)
	if err != nil {
		return ExternRef{}, err
	}
	defer operation.end()
	token, err := rt.references().issueExternref(value)
	if err != nil {
		return ExternRef{}, err
	}
	return ExternRef{token: token}, nil
}

// ExternRefValue resolves a token issued by this runtime. It returns false for
// forged, stale, or incompatible-store tokens. Null resolves to (nil, true).
func (rt *Runtime) ExternRefValue(ref ExternRef) (any, bool) {
	if ref.IsNull() {
		return nil, true
	}
	if rt == nil || rt.references() == nil {
		return nil, false
	}
	operation, err := rt.beginOperation("ExternRefValue", false)
	if err != nil {
		return nil, false
	}
	defer operation.end()
	return rt.references().resolveExternref(ref.token)
}

// ReleaseExternRef releases the host value retained by ref. It returns false
// for a stale, forged, or foreign token. The caller must first remove the token
// from every Wasm table, global, and other location that may still use it.
func (rt *Runtime) ReleaseExternRef(ref ExternRef) bool {
	if ref.IsNull() {
		return true
	}
	if rt == nil || rt.references() == nil {
		return false
	}
	operation, err := rt.beginOperation("ReleaseExternRef", false)
	if err != nil {
		return false
	}
	defer operation.end()
	return rt.references().releaseExternref(ref.token)
}

// NewExternRef registers value in this instance's reference store. Runtime
// instances use their shared runtime store; standalone instances create a lazy
// private store whose tokens are incompatible with other standalone instances.
func (in *Instance) NewExternRef(value any) (ExternRef, error) {
	if in == nil {
		return ExternRef{}, fmt.Errorf("wago: nil instance")
	}
	if err := in.beginInvocation(); err != nil {
		return ExternRef{}, err
	}
	defer in.endInvocation()
	store, err := in.referenceStoreForBoundary()
	if err != nil {
		return ExternRef{}, err
	}
	token, err := store.issueExternref(value)
	if err != nil {
		return ExternRef{}, err
	}
	return ExternRef{token: token}, nil
}

// ExternRefValue resolves a token issued by this instance's compatible store.
// It returns false for forged, stale, cross-runtime, or cross-private-store
// tokens. Null resolves to (nil, true).
func (in *Instance) ExternRefValue(ref ExternRef) (any, bool) {
	if ref.IsNull() {
		return nil, true
	}
	if in == nil || in.rt != nil && in.rt.isClosed() {
		return nil, false
	}
	in.lifeMu.Lock()
	store := in.refStore
	in.lifeMu.Unlock()
	if store == nil && in.rt != nil {
		store = in.rt.references()
	}
	if store == nil {
		return nil, false
	}
	return store.resolveExternref(ref.token)
}

// ReleaseExternRef releases an externref from this instance's compatible store.
// The token must no longer be reachable by Wasm. Stale and foreign tokens fail.
func (in *Instance) ReleaseExternRef(ref ExternRef) bool {
	if ref.IsNull() {
		return true
	}
	if in == nil || in.rt != nil && in.rt.isClosed() {
		return false
	}
	in.lifeMu.Lock()
	store := in.refStore
	in.lifeMu.Unlock()
	if store == nil && in.rt != nil {
		store = in.rt.references()
	}
	if store == nil {
		return false
	}
	return store.releaseExternref(ref.token)
}

func (in *Instance) validExternrefToken(token uint64) bool {
	if token == 0 {
		return true
	}
	if in == nil || in.refStore == nil {
		return false
	}
	_, ok := in.refStore.resolveExternref(token)
	return ok
}

// publicExternFromGlobal maps an externref global cell to its public token when
// the instance converts GC references. Such cells hold the same internal word as
// an externref result, so global reads must use the result conversion. handled
// is false when ordinary host-issued tokens apply.
func (in *Instance) publicExternFromGlobal(bits uint64) (public uint64, handled bool, err error) {
	if in.usesStagedExternConversion() {
		conversion := in.existingGCExternConversionState()
		if conversion == nil {
			return 0, true, fmt.Errorf("extern conversion state is unavailable")
		}
		public, err = conversion.publicExternFromInternal(bits)
		return public, true, err
	}
	if bits != 0 && in != nil && in.gc != nil && in.gc.V6Store() != nil && bits>>32 == 0 {
		if in.gc.V6IsExternValRef(gc.Ref(uint32(bits))) {
			tok, ok := in.gc.V6TokenFromExternVal(uint32(bits))
			if !ok {
				return 0, true, fmt.Errorf("invalid externval global word %#x", bits)
			}
			return tok, true, nil
		}
		if conversion := in.existingGCExternConversionState(); conversion != nil {
			public, err = conversion.publicExternFromInternal(bits)
			return public, true, err
		}
	}
	return bits, false, nil
}

// internalExternForGlobal is the inverse of publicExternFromGlobal for writes.
func (in *Instance) internalExternForGlobal(bits uint64) (internal uint64, handled bool, err error) {
	if in.usesStagedExternConversion() {
		conversion := in.existingGCExternConversionState()
		if conversion == nil {
			return 0, true, fmt.Errorf("extern conversion state is unavailable")
		}
		internal, err = conversion.internalExternFromPublic(bits)
		return internal, true, err
	}
	if bits != 0 && in != nil && in.gc != nil && in.gc.V6Store() != nil {
		if !in.validExternrefToken(bits) {
			return 0, true, fmt.Errorf("invalid externref token")
		}
		wr, ok := in.gc.V6ExternValFromToken(bits, 0)
		if !ok {
			return 0, true, fmt.Errorf("failed to map externref global value")
		}
		return uint64(wr), true, nil
	}
	return bits, false, nil
}

func (in *Instance) usesStagedExternConversion() bool {
	return gcExternConversionForImage && in != nil && in.c != nil && in.c.stagedGCStructProduct() == stagedGCStructExtern
}
