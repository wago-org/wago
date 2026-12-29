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

	// Reassemble Wasm binary in canonical section order:
	// omit section 8 (start) and update section 12 (datacount) to match totalDataSegs.
	var out bytes.Buffer
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	wroteData := false
	for _, sec := range secs {
		switch sec.id {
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
	if !wroteData && newDataPayload != nil {
		writeRawWasmSection(&out, 11, newDataPayload)
	}
	_ = wasm.I32
	_ = math.Float32bits
	return out.Bytes(), nil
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
