// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package shared

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"github.com/wago-org/wago/internal/buildfeatures"
	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/nativeabi"
)

// EHRootMapConfig parameterizes BuildExceptionRootMaps for a backend's frame
// layout without duplicating the module tag/try_table scan across architectures.
type EHRootMapConfig struct {
	FrameHdrBytes    int
	EHRecordSlots    int
	EHRootSlots      int
	EHMaxPayload     int
	LegacyTryRecords int
	LegacyRootRecs   int
	LocalSlots       func(ft *wasm.CompType, locals wasm.Locals) (int, error)
}

func ehModuleTagType(m *wasm.Module, idx uint32) (wasm.TagType, bool) {
	importedTags := uint32(m.ImportedTagCount())
	if idx < importedTags {
		tag := uint32(0)
		for i := range m.Imports {
			im := &m.Imports[i]
			if im.Type.Kind != wasm.ExternTag {
				continue
			}
			if tag == idx {
				return im.Type.TagType(), true
			}
			tag++
		}
		return wasm.TagType{}, false
	}
	local := idx - importedTags
	if int(local) >= len(m.Tags) {
		return wasm.TagType{}, false
	}
	return m.Tags[local], true
}

func catchAllPayloadRootKinds(m *wasm.Module, maxPayloadWords int) ([EHPayloadLanes]nativeabi.RootKind, [EHPayloadLanes]bool, error) {
	var kinds [EHPayloadLanes]nativeabi.RootKind
	var roots, scalars [EHPayloadLanes]bool
	mergeTag := func(tagType wasm.TagType, tag uint32) error {
		var ft wasm.CompType
		if !m.ResolveTypeFunc(tagType.Type.Index, &ft) || len(ft.Params) > maxPayloadWords {
			return fmt.Errorf("tag %d payload is unsupported", tag)
		}
		for payload, typ := range ft.Params {
			lane := EHPayloadLane(m, typ, payload)
			kind, isReference := EHPayloadRootKind(m, typ)
			if !isReference {
				scalars[lane] = true
				if roots[lane] {
					return fmt.Errorf("payload %d mixes scalar and reference ownership", payload)
				}
				continue
			}
			if scalars[lane] {
				return fmt.Errorf("payload %d mixes scalar and reference ownership", payload)
			}
			kinds[lane], roots[lane] = kind, true
		}
		return nil
	}
	tag := uint32(0)
	importedTags := uint32(m.ImportedTagCount())
	for i := range m.Imports {
		if tag == importedTags {
			break
		}
		im := &m.Imports[i]
		if im.Type.Kind != wasm.ExternTag {
			continue
		}
		if err := mergeTag(im.Type.TagType(), tag); err != nil {
			return kinds, roots, err
		}
		tag++
	}
	for _, tagType := range m.Tags {
		if err := mergeTag(tagType, tag); err != nil {
			return kinds, roots, err
		}
		tag++
	}
	for lane := EHGCLaneBase; lane < EHPayloadLanes; lane++ {
		kinds[lane], roots[lane] = nativeabi.RootGCRef, true
	}
	return kinds, roots, nil
}

// BuildExceptionRootMaps describes reference payloads copied into each
// function's exception root slots.
func BuildExceptionRootMaps(m *wasm.Module, cfg EHRootMapConfig) ([]nativeabi.FunctionRootMap, error) {
	if buildfeatures.ExceptionHandling == 0 || m == nil {
		return nil, nil
	}
	hasTryTable := false
	for i := range m.Code {
		if bytes.IndexByte(m.Code[i].BodyBytes, 0x1f) >= 0 {
			hasTryTable = true
			break
		}
	}
	if !hasTryTable {
		return nil, nil
	}
	maps := make([]nativeabi.FunctionRootMap, 0, len(m.Code))
	classifier := wasm.NewModuleInstructionClassifier(m, true)
	var catchAllKinds [EHPayloadLanes]nativeabi.RootKind
	var catchAllRoots [EHPayloadLanes]bool
	catchAllReady := false
	for function := range m.Code {
		ft, ok := m.LocalFuncType(function)
		if !ok {
			return nil, fmt.Errorf("exception root map function %d type is unavailable", function)
		}
		nLocalSlots, err := cfg.LocalSlots(ft, m.Code[function].Locals)
		if err != nil {
			return nil, fmt.Errorf("exception root map function %d locals: %w", function, err)
		}
		shape := EHFrameShape{TryRecords: cfg.LegacyTryRecords, RootRecords: cfg.LegacyRootRecs}
		if len(m.Code[function].BodyBytes) != 0 {
			shape, err = ScanEHFrameShape(&classifier, m.Code[function].BodyBytes)
			if err != nil {
				return nil, fmt.Errorf("exception root map function %d: %w", function, err)
			}
		}
		frameBytes := cfg.FrameHdrBytes + 8*nLocalSlots + (shape.TryRecords*cfg.EHRecordSlots+shape.RootRecords*cfg.EHRootSlots)*8
		rootCount := 0
		var slots []nativeabi.RootSlot
		r := wasm.NewReader(m.Code[function].BodyBytes)
		var imm wasm.InstructionImmediate
		for r.HasNext() {
			op, err := r.Byte()
			if err != nil {
				return nil, err
			}
			if op != 0x1f {
				if err := classifier.ClassifyInto(r, op, &imm); err != nil {
					return nil, fmt.Errorf("exception root map function %d: %w", function, err)
				}
				continue
			}
			if _, err := r.BlockType(); err != nil {
				return nil, err
			}
			n, err := r.U32()
			if err != nil {
				return nil, err
			}
			for i := uint32(0); i < n; i++ {
				kindByte, err := r.Byte()
				if err != nil {
					return nil, err
				}
				kind := wasm.CatchKind(kindByte)
				var tag uint32
				if kind == wasm.CatchTag || kind == wasm.CatchRef {
					tag, err = r.U32()
					if err != nil {
						return nil, err
					}
				}
				if _, err := r.U32(); err != nil {
					return nil, err
				}
				if kind != wasm.CatchRef && kind != wasm.CatchAllRef {
					continue
				}
				if rootCount >= shape.RootRecords {
					return nil, fmt.Errorf("exception root map function %d exceeds %d reserved roots", function, shape.RootRecords)
				}
				rootOff := cfg.FrameHdrBytes + 8*nLocalSlots + shape.TryRecords*cfg.EHRecordSlots*8 + rootCount*cfg.EHRootSlots*8
				if kind == wasm.CatchRef {
					tagType, ok := ehModuleTagType(m, tag)
					if !ok {
						return nil, fmt.Errorf("exception root map function %d tag %d is unavailable", function, tag)
					}
					var tagFunc wasm.CompType
					if !m.ResolveTypeFunc(tagType.Type.Index, &tagFunc) || len(tagFunc.Params) > cfg.EHMaxPayload {
						return nil, fmt.Errorf("exception root map function %d tag %d payload is unsupported", function, tag)
					}
					startSlot := len(slots)
					for payload, typ := range tagFunc.Params {
						rootKind, isReference := EHPayloadRootKind(m, typ)
						if isReference {
							lane := EHPayloadLane(m, typ, payload)
							slots = append(slots, nativeabi.RootSlot{Offset: uint32(rootOff + 8 + lane*8), Kind: rootKind})
						}
					}
					if len(slots)-startSlot > 1 {
						slices.SortFunc(slots[startSlot:], func(a, b nativeabi.RootSlot) int {
							return cmp.Compare(a.Offset, b.Offset)
						})
					}
				} else {
					if !catchAllReady {
						catchAllKinds, catchAllRoots, err = catchAllPayloadRootKinds(m, cfg.EHMaxPayload)
						if err != nil {
							return nil, fmt.Errorf("exception root map function %d catch_all_ref: %w", function, err)
						}
						catchAllReady = true
					}
					for lane, isReference := range catchAllRoots {
						if isReference {
							slots = append(slots, nativeabi.RootSlot{Offset: uint32(rootOff + 8 + lane*8), Kind: catchAllKinds[lane]})
						}
					}
				}
				rootCount++
			}
		}
		if len(slots) != 0 {
			slices.SortFunc(slots, func(a, b nativeabi.RootSlot) int {
				return cmp.Compare(a.Offset, b.Offset)
			})
			maps = append(maps, nativeabi.FunctionRootMap{LocalFunction: uint32(function), FrameBytes: uint32(frameBytes), Slots: slots})
		}
	}
	if err := nativeabi.ValidateRootMaps(maps, len(m.Code)); err != nil {
		return nil, err
	}
	return maps, nil
}
