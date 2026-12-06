// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"fmt"

	"github.com/wago-org/wago/src/core/compiler/backend/railshot/shared"
)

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

func (f *fn) compactNative() bool {
	return !nativeCompactionDisabled && (nativeCompactionEnabled || f.policy.CompactNative)
}

func (f *fn) finalizeNativeCode(internalOff int) (int, error) {
	// Mandatory branch patches also occur after body lowering, in return, trap,
	// and adapter code. Reject failures before any optional finalization path.
	if f.representationLimit != functionRepresentationOK {
		return 0, f.representationError()
	}
	if !nativeFinalizerEnabled {
		return internalOff, nil
	}
	if f.scratchState().fragmentOverflow {
		return 0, fmt.Errorf("arm64 finalizer: fragment offset exceeds 32-bit function domain")
	}
	if nativeFinalizerValidate {
		if err := f.validateFinalizerInventory(internalOff); err != nil {
			return 0, err
		}
	}
	oldLen := len(f.a.B)
	if uint64(oldLen) > uint64(^uint32(0)) {
		return 0, fmt.Errorf("arm64 finalizer: finalizer: invalid %d-byte function length", oldLen)
	}
	offsets := finalNativeOffsets{length: oldLen}
	frameDeleted := 0
	if f.compactNative() {
		var err error
		offsets.compact, frameDeleted, err = f.compactFinalNativeCode()
		if err != nil {
			return 0, err
		}
	}
	codeLen := len(f.a.B)
	if profileEnabled && f.stats != nil && f.stats.RecordSources {
		sites, err := shared.RemapNativeCodeSites(f.stats.CodeSites, offsets)
		if err != nil {
			return 0, err
		}
		f.stats.CodeSites = sites
		mapped, err := shared.RemapNativeSources(f.stats.SourceRanges, offsets)
		if err != nil {
			return 0, err
		}
		f.stats.SourceRanges = mapped
		start, _, ok := offsets.MapRange(internalOff, internalOff)
		if !ok {
			return 0, fmt.Errorf("invalid profile internal entry")
		}
		f.stats.SourceInternalOffset = start
	}

	mappedInternal, err := mapFinalOffset(offsets, internalOff, codeLen, "internal entry")
	if err != nil {
		return 0, err
	}
	internalOff = mappedInternal
	if f.nativeImportRouter > 0 {
		mapped, err := mapFinalOffset(offsets, f.nativeImportRouter, codeLen, "native import router")
		if err != nil {
			return 0, err
		}
		f.nativeImportRouter = mapped
	}
	for i := range f.relocs {
		mapped, err := mapFinalOffset(offsets, int(f.relocs[i].at), codeLen, "call relocation")
		if err != nil {
			return 0, err
		}
		if uint64(mapped) >= uint64(invalidCallRelocField) {
			return 0, fmt.Errorf("arm64 finalizer: call relocation offset %#x exceeds compact domain", mapped)
		}
		f.relocs[i].at = uint32(mapped)
	}
	if f.adapterReturnOff != 0 {
		mapped, err := mapFinalOffset(offsets, f.adapterReturnOff, codeLen, "adapter return")
		if err != nil {
			return 0, err
		}
		f.adapterReturnOff = mapped
	}
	if f.trapBodyEnd > f.trapBodyOff {
		mappedOff, err := mapFinalOffset(offsets, f.trapBodyOff, codeLen, "trap body start")
		if err != nil {
			return 0, err
		}
		mappedEnd, err := mapFinalOffset(offsets, f.trapBodyEnd, codeLen, "trap body end")
		if err != nil {
			return 0, err
		}
		f.trapBodyOff, f.trapBodyEnd = mappedOff, mappedEnd
	}
	if plan := f.gcFrameRoots; plan != nil {
		if plan.AdapterReturnOffset != 0 {
			mapped, err := mapFinalOffset(offsets, int(plan.AdapterReturnOffset), codeLen, "GC adapter return")
			if err != nil {
				return 0, err
			}
			plan.AdapterReturnOffset = uint32(mapped)
		}
		var callsiteErr error
		if !plan.VisitCallsites(func(_ int, callsite shared.GCFrameCallsite) bool {
			var mapped int
			mapped, callsiteErr = mapFinalOffset(offsets, int(callsite.ReturnOffset()), codeLen, "GC call return")
			if callsiteErr != nil {
				return false
			}
			callsite.SetReturnOffset(uint32(mapped))
			return true
		}) {
			if callsiteErr != nil {
				return 0, callsiteErr
			}
			return 0, fmt.Errorf("arm64: malformed GC callsite stream")
		}
	}
	if codeLen != oldLen {
		f.remapNativeSizeStats(offsets.compact, internalOff, frameDeleted)
	}
	return internalOff, nil
}

func mapFinalOffset(offsets finalNativeOffsets, off, codeLen int, what string) (int, error) {
	if offsets.compact == nil {
		if uint(off) <= uint(offsets.length) {
			return off, nil
		}
	} else if mapped, ok := offsets.compact.Map(off); ok {
		return mapped, nil
	}
	return 0, fmt.Errorf("arm64 identity finalizer: %s offset %d is outside %d-byte function", what, off, codeLen)
}
