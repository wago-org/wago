// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

func (f *fn) recordFinalizerMarker(off int, marker finalizerMarker) {
	if !nativeFinalizerEnabled || !nativeFinalizerValidate {
		return
	}
	sc := f.scratchState()
	if sc.finalizerMarkers == nil {
		sc.finalizerMarkers = make(map[int]bool, 16)
	}
	sc.finalizerMarkers[finalizerMarkerKey(off, marker)] = true
}

func (f *fn) recordJumpTableData(start, end int) {
	f.noteReuseData(start, end, true)
	f.opaqueFragments = true
	f.recordFinalizerFragment(start, end, fragmentJumpData)
	f.recordFinalizerMarker(start, markerJumpDataStart)
	f.recordFinalizerMarker(end, markerJumpDataEnd)
}

func (f *fn) recordOpaqueData(start, end int) {
	f.noteReuseData(start, end, false)
	if end > start {
		f.opaqueFragments = true
		f.recordFinalizerFragment(start, end, fragmentOpaqueData)
		f.recordFinalizerMarker(start, markerOpaqueDataStart)
		f.recordFinalizerMarker(end, markerOpaqueDataEnd)
	}
}

func (f *fn) recordFinalizerFragment(start, end int, kind finalizerFragmentKind) {
	if !nativeFinalizerEnabled || !f.compactNative() || end <= start {
		return
	}
	sc := f.scratchState()
	if start < 0 || uint64(end) > uint64(^uint32(0)) {
		sc.fragmentOverflow = true
		return
	}
	sc.finalFragments = append(sc.finalFragments, finalizerFragment{start: uint32(start), end: uint32(end), kind: kind})
}

func (f *fn) recordPCRelative(off int) {
	if nativeFinalizerEnabled {
		f.scratchState().hasPCRelative = true
	}
	f.recordFinalizerMarker(off, markerPCRelative)
}
