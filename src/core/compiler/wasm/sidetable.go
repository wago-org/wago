// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wasm

// SidetableKind classifies a Wizard-style control-flow sidetable record.
type SidetableKind uint8

const (
	SidetableIf SidetableKind = iota + 1
	SidetableElse
	SidetableBr
	SidetableBrIf
	SidetableBrTable
)

const (
	SidetableFlagBackedge uint8 = 1 << 0
)

// SidetableEntry is a compact, pointer-free control-flow side-table record
// emitted during a single zero-copy pass over validated function BodyBytes.
// It contains no Go pointers so the Go GC never scans it.
type SidetableEntry struct {
	SourcePC uint32
	TargetPC uint32
	ValCount uint16
	Kind     SidetableKind
	Flags    uint8
}

// FuncSidetableSpan locates one local function's entries in ModuleSidetable.
type FuncSidetableSpan struct {
	Offset    uint32
	Count     uint32
	LoopCount uint16
	MaxDepth  uint16
}

// ModuleSidetable stores compact control-flow targets for all local functions
// in a validated module using flat, pointer-free arrays.
type ModuleSidetable struct {
	Entries []SidetableEntry
	Spans   []FuncSidetableSpan
}

// ForFunc returns the sidetable slice for local function localIdx.
func (st *ModuleSidetable) ForFunc(localIdx int) []SidetableEntry {
	if st == nil || localIdx < 0 || localIdx >= len(st.Spans) {
		return nil
	}
	sp := st.Spans[localIdx]
	if sp.Count == 0 {
		return nil
	}
	return st.Entries[sp.Offset : sp.Offset+sp.Count]
}

// StorageBytes returns the total raw byte footprint of the flat sidetable arrays.
func (st *ModuleSidetable) StorageBytes() int {
	if st == nil {
		return 0
	}
	return len(st.Entries)*12 + len(st.Spans)*12
}

type sidetableFrame struct {
	isLoop     bool
	isIf       bool
	startPC    uint32
	ifEntryIdx int
	elseIdx    int
	arity      uint16
	patchStart int
}

type sidetablePatch struct {
	entryIdx int
	frameIdx int
}

// BuildFuncSidetable builds a Wizard-style control-flow sidetable for a single
// local function funcIdx into dst (appending to dst[:0]) so callers can reuse
// O(single-function) scratch without allocating per-module sidetables for dead
// functions.
func BuildFuncSidetable(m *Module, funcIdx int, dst []SidetableEntry) ([]SidetableEntry, FuncSidetableSpan, error) {
	dst = dst[:0]
	if m == nil || funcIdx < 0 || funcIdx >= len(m.Code) {
		return dst, FuncSidetableSpan{}, nil
	}
	body := m.Code[funcIdx].BodyBytes
	if len(body) == 0 {
		return dst, FuncSidetableSpan{}, nil
	}
	var r reader
	var imm InstructionImmediate
	var framesBuf [32]sidetableFrame
	var patchesBuf [64]sidetablePatch
	frames := framesBuf[:0]
	patches := patchesBuf[:0]
	widths := moduleMemargWidths(m)
	_, multiMem := m.MemoryType(1)

	var fnResultArity uint16
	if ft, ok := m.LocalFuncType(funcIdx); ok && len(ft.Results) <= 0xFFFF {
		fnResultArity = uint16(len(ft.Results))
	}
	frames = append(frames, sidetableFrame{
		startPC:    0,
		ifEntryIdx: -1,
		elseIdx:    -1,
		arity:      fnResultArity,
	})
	r.reset(body)
	var loopCount uint16
	var maxDepth uint16 = 1

	for r.has() {
		pc := uint32(r.off())
		op, err := r.byte()
		if err != nil {
			return dst, FuncSidetableSpan{}, err
		}
		switch op {
		case 0x02, 0x03, 0x04:
			bt, err := decodeBlockType(&r)
			if err != nil {
				return dst, FuncSidetableSpan{}, err
			}
			arity := blockBranchArity(m, bt, op == 0x03)
			f := sidetableFrame{
				isLoop:     op == 0x03,
				isIf:       op == 0x04,
				startPC:    uint32(r.off()),
				ifEntryIdx: -1,
				elseIdx:    -1,
				arity:      arity,
				patchStart: len(patches),
			}
			if op == 0x03 && loopCount < 0xFFFF {
				loopCount++
			}
			if op == 0x04 {
				f.ifEntryIdx = len(dst)
				dst = append(dst, SidetableEntry{
					SourcePC: pc,
					ValCount: arity,
					Kind:     SidetableIf,
				})
			}
			frames = append(frames, f)
			if uint16(len(frames)) > maxDepth {
				maxDepth = uint16(len(frames))
			}
		case 0x05:
			if len(frames) == 0 {
				continue
			}
			top := &frames[len(frames)-1]
			if top.ifEntryIdx >= 0 {
				dst[top.ifEntryIdx].TargetPC = uint32(r.off())
			}
			top.elseIdx = len(dst)
			dst = append(dst, SidetableEntry{
				SourcePC: pc,
				ValCount: top.arity,
				Kind:     SidetableElse,
			})
		case 0x0b:
			if len(frames) == 0 {
				continue
			}
			endPC := uint32(r.off())
			topIdx := len(frames) - 1
			top := frames[topIdx]
			if top.ifEntryIdx >= 0 && top.elseIdx < 0 {
				dst[top.ifEntryIdx].TargetPC = endPC
			}
			if top.elseIdx >= 0 {
				dst[top.elseIdx].TargetPC = endPC
			}
			w := 0
			for _, p := range patches {
				if p.frameIdx == topIdx {
					dst[p.entryIdx].TargetPC = endPC
				} else {
					patches[w] = p
					w++
				}
			}
			patches = patches[:w]
			frames = frames[:topIdx]
		case 0x0c, 0x0d:
			depth, err := r.u32()
			if err != nil {
				return dst, FuncSidetableSpan{}, err
			}
			kind := SidetableBr
			if op == 0x0d {
				kind = SidetableBrIf
			}
			if int(depth) < len(frames) {
				targetFrameIdx := len(frames) - 1 - int(depth)
				tf := frames[targetFrameIdx]
				entry := SidetableEntry{
					SourcePC: pc,
					ValCount: tf.arity,
					Kind:     kind,
				}
				if tf.isLoop {
					entry.TargetPC = tf.startPC
					entry.Flags |= SidetableFlagBackedge
					dst = append(dst, entry)
				} else {
					idx := len(dst)
					dst = append(dst, entry)
					patches = append(patches, sidetablePatch{entryIdx: idx, frameIdx: targetFrameIdx})
				}
			}
		case 0x0e:
			n, err := r.u32()
			if err != nil {
				return dst, FuncSidetableSpan{}, err
			}
			for j := uint32(0); j <= n; j++ {
				depth, err := r.u32()
				if err != nil {
					return dst, FuncSidetableSpan{}, err
				}
				if int(depth) < len(frames) {
					targetFrameIdx := len(frames) - 1 - int(depth)
					tf := frames[targetFrameIdx]
					entry := SidetableEntry{
						SourcePC: pc,
						ValCount: tf.arity,
						Kind:     SidetableBrTable,
					}
					if tf.isLoop {
						entry.TargetPC = tf.startPC
						entry.Flags |= SidetableFlagBackedge
						dst = append(dst, entry)
					} else {
						idx := len(dst)
						dst = append(dst, entry)
						patches = append(patches, sidetablePatch{entryIdx: idx, frameIdx: targetFrameIdx})
					}
				}
			}
		default:
			imm = InstructionImmediate{}
			if _, err := classifyExprOpAfterOpcodeWithWidths(&r, op, &imm, widths, multiMem); err != nil {
				return dst, FuncSidetableSpan{}, err
			}
		}
	}
	return dst, FuncSidetableSpan{
		Offset:    0,
		Count:     uint32(len(dst)),
		LoopCount: loopCount,
		MaxDepth:  maxDepth,
	}, nil
}

// BuildModuleSidetable builds a Wizard-style control-flow sidetable over m's
// raw BodyBytes in a single allocation-light, zero-AST pass.
func BuildModuleSidetable(m *Module) (*ModuleSidetable, error) {
	if m == nil {
		return &ModuleSidetable{}, nil
	}
	nFuncs := len(m.Code)
	st := &ModuleSidetable{
		Spans: make([]FuncSidetableSpan, nFuncs),
	}
	if nFuncs == 0 {
		return st, nil
	}

	var r reader
	var imm InstructionImmediate
	frames := make([]sidetableFrame, 0, 32)
	patches := make([]sidetablePatch, 0, 64)
	widths := moduleMemargWidths(m)
	_, multiMem := m.MemoryType(1)

	for i := 0; i < nFuncs; i++ {
		body := m.Code[i].BodyBytes
		if len(body) == 0 {
			continue
		}
		startOff := uint32(len(st.Entries))
		frames = frames[:0]
		patches = patches[:0]

		var fnResultArity uint16
		if ft, ok := m.LocalFuncType(i); ok && len(ft.Results) <= 0xFFFF {
			fnResultArity = uint16(len(ft.Results))
		}
		frames = append(frames, sidetableFrame{
			startPC:    0,
			ifEntryIdx: -1,
			elseIdx:    -1,
			arity:      fnResultArity,
		})

		r.reset(body)
		var loopCount uint16
		var maxDepth uint16 = 1

		for r.has() {
			pc := uint32(r.off())
			op, err := r.byte()
			if err != nil {
				return nil, err
			}
			switch op {
			case 0x02, 0x03, 0x04: // block, loop, if
				bt, err := decodeBlockType(&r)
				if err != nil {
					return nil, err
				}
				arity := blockBranchArity(m, bt, op == 0x03)
				f := sidetableFrame{
					isLoop:     op == 0x03,
					isIf:       op == 0x04,
					startPC:    uint32(r.off()),
					ifEntryIdx: -1,
					elseIdx:    -1,
					arity:      arity,
					patchStart: len(patches),
				}
				if op == 0x03 && loopCount < 0xFFFF {
					loopCount++
				}
				if op == 0x04 {
					f.ifEntryIdx = len(st.Entries)
					st.Entries = append(st.Entries, SidetableEntry{
						SourcePC: pc,
						ValCount: arity,
						Kind:     SidetableIf,
					})
				}
				frames = append(frames, f)
				if uint16(len(frames)) > maxDepth {
					maxDepth = uint16(len(frames))
				}
			case 0x05: // else
				if len(frames) == 0 {
					continue
				}
				top := &frames[len(frames)-1]
				if top.ifEntryIdx >= 0 {
					st.Entries[top.ifEntryIdx].TargetPC = uint32(r.off())
				}
				top.elseIdx = len(st.Entries)
				st.Entries = append(st.Entries, SidetableEntry{
					SourcePC: pc,
					ValCount: top.arity,
					Kind:     SidetableElse,
				})
			case 0x0b: // end
				if len(frames) == 0 {
					continue
				}
				endPC := uint32(r.off())
				topIdx := len(frames) - 1
				top := frames[topIdx]
				if top.ifEntryIdx >= 0 && top.elseIdx < 0 {
					st.Entries[top.ifEntryIdx].TargetPC = endPC
				}
				if top.elseIdx >= 0 {
					st.Entries[top.elseIdx].TargetPC = endPC
				}
				// Resolve forward branches targeting this frame.
				w := 0
				for _, p := range patches {
					if p.frameIdx == topIdx {
						st.Entries[p.entryIdx].TargetPC = endPC
					} else {
						patches[w] = p
						w++
					}
				}
				patches = patches[:w]
				frames = frames[:topIdx]
			case 0x0c, 0x0d: // br, br_if
				depth, err := r.u32()
				if err != nil {
					return nil, err
				}
				kind := SidetableBr
				if op == 0x0d {
					kind = SidetableBrIf
				}
				if int(depth) < len(frames) {
					targetFrameIdx := len(frames) - 1 - int(depth)
					tf := frames[targetFrameIdx]
					entry := SidetableEntry{
						SourcePC: pc,
						ValCount: tf.arity,
						Kind:     kind,
					}
					if tf.isLoop {
						entry.TargetPC = tf.startPC
						entry.Flags |= SidetableFlagBackedge
						st.Entries = append(st.Entries, entry)
					} else {
						idx := len(st.Entries)
						st.Entries = append(st.Entries, entry)
						patches = append(patches, sidetablePatch{entryIdx: idx, frameIdx: targetFrameIdx})
					}
				}
			case 0x0e: // br_table
				n, err := r.u32()
				if err != nil {
					return nil, err
				}
				for j := uint32(0); j <= n; j++ {
					depth, err := r.u32()
					if err != nil {
						return nil, err
					}
					if int(depth) < len(frames) {
						targetFrameIdx := len(frames) - 1 - int(depth)
						tf := frames[targetFrameIdx]
						entry := SidetableEntry{
							SourcePC: pc,
							ValCount: tf.arity,
							Kind:     SidetableBrTable,
						}
						if tf.isLoop {
							entry.TargetPC = tf.startPC
							entry.Flags |= SidetableFlagBackedge
							st.Entries = append(st.Entries, entry)
						} else {
							idx := len(st.Entries)
							st.Entries = append(st.Entries, entry)
							patches = append(patches, sidetablePatch{entryIdx: idx, frameIdx: targetFrameIdx})
						}
					}
				}
			default:
				imm = InstructionImmediate{}
				if _, err := classifyExprOpAfterOpcodeWithWidths(&r, op, &imm, widths, multiMem); err != nil {
					return nil, err
				}
			}
		}

		st.Spans[i] = FuncSidetableSpan{
			Offset:    startOff,
			Count:     uint32(len(st.Entries)) - startOff,
			LoopCount: loopCount,
			MaxDepth:  maxDepth,
		}
	}
	return st, nil
}

func blockBranchArity(m *Module, bt BlockType, isLoop bool) uint16 {
	switch bt.Kind {
	case BlockVoid:
		return 0
	case BlockVal:
		if isLoop {
			return 0
		}
		return 1
	case BlockTypeIndex:
		if ft, ok := m.TypeFunc(bt.Type.Index); ok {
			if isLoop {
				if len(ft.Params) <= 0xFFFF {
					return uint16(len(ft.Params))
				}
			} else if len(ft.Results) <= 0xFFFF {
				return uint16(len(ft.Results))
			}
		}
	}
	return 0
}
