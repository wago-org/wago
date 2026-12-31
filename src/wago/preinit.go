// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	wruntime "github.com/wago-org/wago/src/core/runtime"
)

// Preinit performs Wizer-style build-time pre-initialization of a WebAssembly
// module: it compiles and instantiates wasmBytes (running its start function
// and optionally calling initExport if non-empty), captures the post-init
// linear memory and mutable global state, and emits a new valid .wasm binary
// with:
//   - the start section removed (so startup initialization is skipped at runtime),
//   - memory min pages updated to the post-init memory size,
//   - global initializers updated to their post-init constant values, and
//   - active data segments replaced by minimal sparse non-zero post-init runs.
func Preinit(wasmBytes []byte, initExport string, opts ...InstantiateOption) ([]byte, error) {
	if len(wasmBytes) < 8 || !bytes.Equal(wasmBytes[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		return nil, fmt.Errorf("wago: preinit: invalid wasm binary header")
	}

	ctx := context.Background()

	rt := NewRuntime()
	defer rt.Close()

	mod, err := rt.Compile(wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("wago: preinit compile: %w", err)
	}
	defer mod.Close()

	inst, err := rt.Instantiate(ctx, mod, opts...)
	if err != nil {
		return nil, fmt.Errorf("wago: preinit instantiate: %w", err)
	}
	defer inst.Close()

	if initExport != "" {
		if _, err := inst.InvokeContext(ctx, initExport); err != nil {
			return nil, fmt.Errorf("wago: preinit invoke %q: %w", initExport, err)
		}
	}

	snap, err := inst.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("wago: preinit snapshot: %w", err)
	}
	defer snap.Close()

	return rewritePreinitWasm(wasmBytes, mod.Compiled(), snap)
}

type rawWasmSection struct {
	id      byte
	payload []byte
}

func parseRawWasmSections(data []byte) ([]rawWasmSection, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("wasm too short")
	}
	pos := 8
	var secs []rawWasmSection
	for pos < len(data) {
		id := data[pos]
		pos++
		size, n, err := readULEB32(data, pos)
		if err != nil {
			return nil, err
		}
		pos += n
		if uint64(size) > uint64(len(data)-pos) {
			return nil, fmt.Errorf("section %d truncated", id)
		}
		secs = append(secs, rawWasmSection{id: id, payload: data[pos : pos+int(size)]})
		pos += int(size)
	}
	return secs, nil
}

func rewritePreinitWasm(orig []byte, compiled *Compiled, snap *InstanceSnapshot) ([]byte, error) {
	secs, err := parseRawWasmSections(orig)
	if err != nil {
		return nil, fmt.Errorf("wago: preinit parse sections: %w", err)
	}

	// Build replacement memory section for local (non-imported) memories only,
	// preserving custom page sizes, shared, and memory64 limit flags.
	var newMemPayload []byte
	memImportCount := compiled.memoryImportCount()
	localMemCount := len(snap.memories) - memImportCount
	if localMemCount > 0 {
		var buf bytes.Buffer
		appendULEB32(&buf, uint32(localMemCount))
		for i := memImportCount; i < len(snap.memories); i++ {
			sm := snap.memories[i]
			def := compiled.memoryDef(i)
			pageBytes := def.pageBytes()
			if pageBytes == 0 {
				pageBytes = 65536
			}
			curPages := uint64(sm.curBytes) / pageBytes
			hasMax := def.HasMax
			maxPages := def.Max
			if !hasMax {
				maxPages = uint64(sm.maxPages)
			}
			if hasMax && maxPages < curPages {
				maxPages = curPages
			}
			flags := byte(0x00)
			if hasMax {
				flags |= 0x01
			}
			if def.Shared {
				flags |= 0x02
			}
			if def.Addr64 {
				flags |= 0x04
			}
			if def.HasPageSize {
				flags |= 0x08
			}
			buf.WriteByte(flags)
			if def.Addr64 {
				appendULEB64(&buf, curPages)
				if hasMax {
					appendULEB64(&buf, maxPages)
				}
			} else {
				appendULEB32(&buf, uint32(curPages))
				if hasMax {
					appendULEB32(&buf, uint32(maxPages))
				}
			}
			if def.HasPageSize {
				appendULEB32(&buf, uint32(def.PageSizeLog2))
			}
		}
		newMemPayload = buf.Bytes()
	}

	// Build replacement global section with post-init constant values.
	var newGlobalPayload []byte
	numImportedGlobals := len(compiled.GlobalImports)
	localGlobals := len(snap.globals) - numImportedGlobals
	if localGlobals > 0 {
		var buf bytes.Buffer
		appendULEB32(&buf, uint32(localGlobals))
		for i := numImportedGlobals; i < len(snap.globals); i++ {
			sg := snap.globals[i]
			valByte, ok := valTypeToWasmByte(sg.typ)
			if !ok {
				return nil, fmt.Errorf("wago: preinit unsupported global %d type %v", i, sg.typ)
			}
			buf.WriteByte(valByte)
			if sg.mutable {
				buf.WriteByte(0x01)
			} else {
				buf.WriteByte(0x00)
			}
			switch sg.typ {
			case ValI32:
				v := int32(binary.LittleEndian.Uint32(sg.raw[:4]))
				buf.WriteByte(0x41) // i32.const
				appendSLEB32(&buf, v)
			case ValI64:
				v := int64(binary.LittleEndian.Uint64(sg.raw[:8]))
				buf.WriteByte(0x42) // i64.const
				appendSLEB64(&buf, v)
			case ValF32:
				bits := binary.LittleEndian.Uint32(sg.raw[:4])
				buf.WriteByte(0x43) // f32.const
				_ = binary.Write(&buf, binary.LittleEndian, bits)
			case ValF64:
				bits := binary.LittleEndian.Uint64(sg.raw[:8])
				buf.WriteByte(0x44) // f64.const
				_ = binary.Write(&buf, binary.LittleEndian, bits)
			default:
				return nil, fmt.Errorf("wago: preinit unsupported global %d type %v", i, sg.typ)
			}
			buf.WriteByte(0x0b) // end
		}
		newGlobalPayload = buf.Bytes()
	}

	// Build replacement data section with minimal non-zero runs of post-init memory,
	// preserving original passive segments and empty placeholders for original active
	// slots when DataCount / bulk-memory passive segments exist so segment indices
	// referenced by memory.init and data.drop stay valid.
	var hasDataCount bool
	var origDataCount uint32
	for _, sec := range secs {
		if sec.id == 12 {
			cnt, _, err := readULEB32(sec.payload, 0)
			if err != nil {
				return nil, fmt.Errorf("wago: preinit parse datacount: %w", err)
			}
			hasDataCount = true
			origDataCount = cnt
			break
		}
	}
	origSlots := uint32(0)
	if hasDataCount {
		origSlots = origDataCount
	}
	if uint32(len(compiled.PassiveData)) > origSlots {
		origSlots = uint32(len(compiled.PassiveData))
	}

	type dataChunk struct {
		memIdx uint32
		offset uint64
		bytes  []byte
	}
	var chunks []dataChunk
	for i, sm := range snap.memories {
		raw, err := sm.backing.ReadBytes()
		if err != nil {
			return nil, fmt.Errorf("wago: preinit read memory %d: %w", i, err)
		}
		// Split into compact non-zero runs (merging small zero gaps <= 32 bytes).
		pos := 0
		for pos < len(raw) {
			for pos < len(raw) && raw[pos] == 0 {
				pos++
			}
			if pos >= len(raw) {
				break
			}
			start := pos
			zeros := 0
			for pos < len(raw) {
				isZero := raw[pos] == 0
				pos++
				if isZero {
					zeros++
					if zeros > 32 {
						break
					}
				} else {
					zeros = 0
				}
			}
			end := pos - zeros
			if end > start {
				chunks = append(chunks, dataChunk{
					memIdx: uint32(i),
					offset: uint64(start),
					bytes:  raw[start:end],
				})
			}
		}
	}

	totalDataSegs := origSlots + uint32(len(chunks))
	var newDataPayload []byte
	if totalDataSegs > 0 {
		var buf bytes.Buffer
		appendULEB32(&buf, totalDataSegs)
		for i := uint32(0); i < origSlots; i++ {
			var segBytes []byte
			if int(i) < len(compiled.PassiveData) && len(compiled.PassiveData[i].Bytes) > 0 {
				dropped := false
				off := int(i) * wruntime.PassiveDataDescBytes
				if off+12 <= len(snap.passiveData) && binary.LittleEndian.Uint32(snap.passiveData[off+8:off+12]) == 0 {
					dropped = true
				}
				if !dropped {
					segBytes = compiled.PassiveData[i].Bytes
				}
			}
			buf.WriteByte(0x01) // passive (empty placeholder for original active or dropped segment)
			appendULEB32(&buf, uint32(len(segBytes)))
			buf.Write(segBytes)
		}
		for _, ch := range chunks {
			if ch.memIdx == 0 {
				buf.WriteByte(0x00) // active, mem 0
			} else {
				buf.WriteByte(0x02) // active, explicit memIdx
				appendULEB32(&buf, ch.memIdx)
			}
			if compiled.memoryDef(int(ch.memIdx)).Addr64 {
				buf.WriteByte(0x42) // i64.const offset
				appendSLEB64(&buf, int64(ch.offset))
			} else {
				buf.WriteByte(0x41) // i32.const offset
				appendSLEB32(&buf, int32(ch.offset))
			}
			buf.WriteByte(0x0b) // end
			appendULEB32(&buf, uint32(len(ch.bytes)))
			buf.Write(ch.bytes)
		}
		newDataPayload = buf.Bytes()
	}

	// Build replacement table (section 4) and element (section 9) payloads when
	// tables exist so post-init table mutations (e.g. table.set, table.grow,
	// table.copy, table.init, elem.drop) are preserved verbatim.
	var newTablePayload []byte
	var newElemPayload []byte
	if len(snap.tables) > 0 {
		origMod, err := wasm.DecodeModule(orig)
		if err != nil {
			return nil, fmt.Errorf("wago: preinit decode module for tables: %w", err)
		}
		tableImportCount := 0
		for _, imp := range origMod.Imports {
			if imp.Type.Kind == wasm.ExternTable {
				tableImportCount++
			}
		}
		tableByIdx := make(map[uint32]snapshotTable, len(snap.tables))
		for _, st := range snap.tables {
			tableByIdx[uint32(st.index)] = st
		}
		// Update section 4 (table) limits if any local table grew during init.
		anyTableGrew := false
		for i, tbl := range origMod.Tables {
			tIdx := uint32(tableImportCount + i)
			if st, ok := tableByIdx[tIdx]; ok && uint64(st.size) > tbl.Type.Limits.Min {
				anyTableGrew = true
				break
			}
		}
		if anyTableGrew && len(origMod.Tables) > 0 {
			var tbuf bytes.Buffer
			appendULEB32(&tbuf, uint32(len(origMod.Tables)))
			for i, tbl := range origMod.Tables {
				tIdx := uint32(tableImportCount + i)
				minSz := tbl.Type.Limits.Min
				if st, ok := tableByIdx[tIdx]; ok && uint64(st.size) > minSz {
					minSz = uint64(st.size)
				}
				maxSz := tbl.Type.Limits.Max
				hasMax := tbl.Type.Limits.HasMax
				if hasMax && maxSz < minSz {
					maxSz = minSz
				}
				if tbl.Init != nil {
					tbuf.WriteByte(0x40)
					tbuf.WriteByte(0x00)
				}
				refByte, ok := preinitRefTypeByte(tbl.Type.Ref)
				if !ok {
					return nil, fmt.Errorf("wago: preinit unsupported grown table %d ref type: %w", tIdx, ErrUnsupported)
				}
				tbuf.WriteByte(refByte)
				flags := byte(0x00)
				if hasMax {
					flags |= 0x01
				}
				if tbl.Type.Limits.Addr64 {
					flags |= 0x04
				}
				tbuf.WriteByte(flags)
				if tbl.Type.Limits.Addr64 {
					appendULEB64(&tbuf, minSz)
					if hasMax {
						appendULEB64(&tbuf, maxSz)
					}
				} else {
					appendULEB32(&tbuf, uint32(minSz))
					if hasMax {
						appendULEB32(&tbuf, uint32(maxSz))
					}
				}
				if tbl.Init != nil {
					tbuf.Write(tbl.Init.BodyBytes)
				}
			}
			newTablePayload = tbuf.Bytes()
		}

		// Collect active element runs from live post-init tables.
		type elemRun struct {
			tableIdx uint32
			addr64   bool
			offset   uint64
			funcs    []uint32
		}
		var elemRuns []elemRun
		for _, st := range snap.tables {
			if !st.isFunc {
				for _, b := range st.raw {
					if b != 0 {
						return nil, fmt.Errorf("wago: preinit non-funcref table %d mutation: %w", st.index, ErrUnsupported)
					}
				}
				continue
			}
			addr64 := false
			if tt, ok := origMod.TableType(uint32(st.index)); ok {
				addr64 = tt.Limits.Addr64
			}
			pos := 0
			for pos < len(st.funcIdxs) {
				for pos < len(st.funcIdxs) && st.funcIdxs[pos] < 0 {
					pos++
				}
				if pos >= len(st.funcIdxs) {
					break
				}
				start := pos
				var run []uint32
				for pos < len(st.funcIdxs) && st.funcIdxs[pos] >= 0 {
					run = append(run, uint32(st.funcIdxs[pos]))
					pos++
				}
				elemRuns = append(elemRuns, elemRun{
					tableIdx: uint32(st.index),
					addr64:   addr64,
					offset:   uint64(start),
					funcs:    run,
				})
			}
		}

		totalElems := uint32(len(origMod.Elements)) + uint32(len(elemRuns))
		if totalElems > 0 {
			var ebuf bytes.Buffer
			appendULEB32(&ebuf, totalElems)
			for i, el := range origMod.Elements {
				switch el.Mode.Kind {
				case wasm.ElemActive:
					// Replace original active segment with an empty passive placeholder
					// so element segment indices stay valid without re-applying stale init.
					ebuf.WriteByte(0x01) // passive
					ebuf.WriteByte(0x00) // elemkind funcref
					appendULEB32(&ebuf, 0)
				case wasm.ElemPassive:
					dropped := i < len(snap.passiveElemLens) && snap.passiveElemLens[i] == 0
					if dropped {
						ebuf.WriteByte(0x01)
						ebuf.WriteByte(0x00)
						appendULEB32(&ebuf, 0)
					} else if err := encodePreinitElem(&ebuf, el, false); err != nil {
						return nil, fmt.Errorf("wago: preinit preserve passive elem %d: %w", i, err)
					}
				case wasm.ElemDeclarative:
					if err := encodePreinitElem(&ebuf, el, true); err != nil {
						return nil, fmt.Errorf("wago: preinit preserve declarative elem %d: %w", i, err)
					}
				}
			}
			for _, er := range elemRuns {
				if er.tableIdx == 0 && !er.addr64 {
					ebuf.WriteByte(0x00) // active, table 0, funcidx vec
					ebuf.WriteByte(0x41) // i32.const
					appendSLEB32(&ebuf, int32(er.offset))
					ebuf.WriteByte(0x0b)
				} else {
					ebuf.WriteByte(0x02) // active, explicit tableIdx, elemkind funcref, funcidx vec
					appendULEB32(&ebuf, er.tableIdx)
					if er.addr64 {
						ebuf.WriteByte(0x42) // i64.const
						appendSLEB64(&ebuf, int64(er.offset))
					} else {
						ebuf.WriteByte(0x41) // i32.const
						appendSLEB32(&ebuf, int32(er.offset))
					}
					ebuf.WriteByte(0x0b)
					ebuf.WriteByte(0x00) // elemkind funcref
				}
				appendULEB32(&ebuf, uint32(len(er.funcs)))
				for _, fi := range er.funcs {
					appendULEB32(&ebuf, fi)
				}
			}
			newElemPayload = ebuf.Bytes()
		}
	}

	// Reassemble Wasm binary in canonical section order:
	// omit section 8 (start) and update section 12 (datacount) to match totalDataSegs.
	var out bytes.Buffer
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	wroteElem := false
	wroteData := false
	for _, sec := range secs {
		if !wroteElem && newElemPayload != nil && sec.id != 0 && (sec.id == 10 || sec.id == 11 || sec.id == 12) {
			writeRawWasmSection(&out, 9, newElemPayload)
			wroteElem = true
		}
		switch sec.id {
		case 4: // table
			if newTablePayload != nil {
				writeRawWasmSection(&out, 4, newTablePayload)
				continue
			}
		case 5: // memory
			if newMemPayload != nil {
				writeRawWasmSection(&out, 5, newMemPayload)
				continue
			}
		case 6: // global
			if newGlobalPayload != nil {
				writeRawWasmSection(&out, 6, newGlobalPayload)
				continue
			}
		case 8: // start — removed!
			continue
		case 9: // element — replaced with post-init table state
			if newElemPayload != nil {
				writeRawWasmSection(&out, 9, newElemPayload)
				wroteElem = true
				continue
			}
			if len(snap.tables) > 0 {
				// All table entries were cleared to null and no passive/declarative segments remain.
				wroteElem = true
				continue
			}
		case 12: // datacount — update to match preserved passive + new active segments
			if hasDataCount {
				var dc bytes.Buffer
				appendULEB32(&dc, totalDataSegs)
				writeRawWasmSection(&out, 12, dc.Bytes())
				continue
			}
			continue
		case 11: // data
			if newDataPayload != nil {
				writeRawWasmSection(&out, 11, newDataPayload)
				wroteData = true
				continue
			}
			wroteData = true
			continue
		}
		writeRawWasmSection(&out, sec.id, sec.payload)
	}
	if !wroteElem && newElemPayload != nil {
		writeRawWasmSection(&out, 9, newElemPayload)
	}
	if !wroteData && newDataPayload != nil {
		writeRawWasmSection(&out, 11, newDataPayload)
	}
	_ = wasm.I32
	_ = math.Float32bits
	return out.Bytes(), nil
}

func preinitRefTypeByte(rt wasm.RefType) (byte, bool) {
	if !rt.Nullable() || rt.Exact() || rt.Heap().Kind() != wasm.HeapAbs {
		return 0, false
	}
	switch rt.Heap().Abs() {
	case wasm.HeapFunc:
		return 0x70, true
	case wasm.HeapExtern:
		return 0x6f, true
	default:
		return 0, false
	}
}

func encodePreinitElem(buf *bytes.Buffer, el wasm.Elem, declarative bool) error {
	switch el.Kind.Kind {
	case wasm.ElemFuncs:
		if declarative {
			buf.WriteByte(0x03)
		} else {
			buf.WriteByte(0x01)
		}
		buf.WriteByte(0x00) // elemkind funcref
		appendULEB32(buf, uint32(len(el.Kind.Funcs)))
		for _, fi := range el.Kind.Funcs {
			appendULEB32(buf, uint32(fi))
		}
		return nil
	case wasm.ElemFuncExprs, wasm.ElemTypedExprs:
		refByte, ok := preinitRefTypeByte(el.Kind.Ref)
		if !ok {
			if el.Kind.Kind == wasm.ElemFuncExprs {
				refByte = 0x70
			} else {
				return fmt.Errorf("unsupported elem ref type: %w", ErrUnsupported)
			}
		}
		if declarative {
			buf.WriteByte(0x07)
		} else {
			buf.WriteByte(0x05)
		}
		buf.WriteByte(refByte)
		appendULEB32(buf, uint32(len(el.Kind.Exprs)))
		for _, ex := range el.Kind.Exprs {
			if len(ex.BodyBytes) == 0 {
				return fmt.Errorf("missing element expr bytes: %w", ErrUnsupported)
			}
			buf.Write(ex.BodyBytes)
		}
		return nil
	default:
		return fmt.Errorf("unsupported elem kind %d: %w", el.Kind.Kind, ErrUnsupported)
	}
}

func writeRawWasmSection(out *bytes.Buffer, id byte, payload []byte) {
	out.WriteByte(id)
	appendULEB32(out, uint32(len(payload)))
	out.Write(payload)
}

func valTypeToWasmByte(t ValType) (byte, bool) {
	switch t {
	case ValI32:
		return 0x7f, true
	case ValI64:
		return 0x7e, true
	case ValF32:
		return 0x7d, true
	case ValF64:
		return 0x7c, true
	default:
		return 0, false
	}
}

func readULEB32(data []byte, pos int) (uint32, int, error) {
	var result uint32
	var shift uint
	for i := 0; i < 5; i++ {
		if pos+i >= len(data) {
			return 0, 0, fmt.Errorf("unexpected EOF in ULEB32")
		}
		b := data[pos+i]
		result |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return result, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, fmt.Errorf("ULEB32 overflow")
}

func appendULEB32(buf *bytes.Buffer, v uint32) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		buf.WriteByte(b)
		if v == 0 {
			break
		}
	}
}

func appendULEB64(buf *bytes.Buffer, v uint64) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		buf.WriteByte(b)
		if v == 0 {
			break
		}
	}
}

func appendSLEB32(buf *bytes.Buffer, v int32) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			buf.WriteByte(b)
			break
		}
		buf.WriteByte(b | 0x80)
	}
}

func appendSLEB64(buf *bytes.Buffer, v int64) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			buf.WriteByte(b)
			break
		}
		buf.WriteByte(b | 0x80)
	}
}
