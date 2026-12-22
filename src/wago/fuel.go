// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

type fuelError string

func (e fuelError) Error() string { return string(e) }

// ErrOutOfFuel is returned when a fuel-metered WebAssembly instance exhausts
// its deterministic instruction fuel budget.
const ErrOutOfFuel = fuelError("wago: out of fuel")

const (
	fuelGlobalExportName        = "__wago_fuel"
	fuelExhaustedSentinel int64 = -1
)

// WithFuelMetering enables deterministic instruction fuel metering on modules
// compiled with this RuntimeConfig. When disabled (the default), compiled code
// incurs zero metering overhead.
func (c *RuntimeConfig) WithFuelMetering(enable bool) *RuntimeConfig {
	c.fuelMetering = enable
	return c
}

// FuelMetering reports whether deterministic fuel metering is enabled.
func (c *RuntimeConfig) FuelMetering() bool {
	if c == nil {
		return false
	}
	return c.fuelMetering
}

func (in *Instance) fuelGlobalCell() ([]byte, bool) {
	if in == nil {
		return nil, false
	}
	if in.fuelResolved {
		return in.fuelCell, len(in.fuelCell) >= 8
	}
	if in.c == nil {
		return nil, false
	}
	in.fuelResolved = true
	idx, ok := in.c.GlobalExports[fuelGlobalExportName]
	if !ok || int(idx) >= len(in.globalCells) {
		return nil, false
	}
	g := in.globalCells[idx]
	if g == nil || g.Type != ValI64 || !g.Mutable || len(g.cell) < 8 {
		return nil, false
	}
	in.fuelCell = g.cell[:8]
	return in.fuelCell, true
}

// SetFuel sets the deterministic fuel budget for a fuel-metered Instance.
// Values above math.MaxInt64 are clamped to math.MaxInt64.
func (in *Instance) SetFuel(fuel uint64) error {
	if in == nil {
		return fmt.Errorf("wago: SetFuel on nil instance")
	}
	if in.hasLazyBacking() {
		if err := in.ensureMaterialized(); err != nil {
			return err
		}
	}
	cell, ok := in.fuelGlobalCell()
	if !ok {
		return fmt.Errorf("wago: instance was not compiled with fuel metering: %w", ErrUnsupported)
	}
	if fuel > math.MaxInt64 {
		fuel = math.MaxInt64
	}
	binary.LittleEndian.PutUint64(cell, fuel)
	return nil
}

// AddFuel adds delta to the remaining fuel budget and returns the new balance.
func (in *Instance) AddFuel(delta uint64) (uint64, error) {
	if in == nil {
		return 0, fmt.Errorf("wago: AddFuel on nil instance")
	}
	if in.hasLazyBacking() {
		if err := in.ensureMaterialized(); err != nil {
			return 0, err
		}
	}
	cell, ok := in.fuelGlobalCell()
	if !ok {
		return 0, fmt.Errorf("wago: instance was not compiled with fuel metering: %w", ErrUnsupported)
	}
	cur := int64(binary.LittleEndian.Uint64(cell))
	if cur < 0 {
		cur = 0
	}
	next := uint64(cur) + delta
	if next < uint64(cur) || next > math.MaxInt64 {
		next = math.MaxInt64
	}
	binary.LittleEndian.PutUint64(cell, next)
	return next, nil
}

// RemainingFuel returns the remaining deterministic fuel budget and whether
// fuel metering is enabled on this instance.
func (in *Instance) RemainingFuel() (uint64, bool) {
	if in == nil {
		return 0, false
	}
	if in.hasLazyBacking() {
		if err := in.ensureMaterialized(); err != nil {
			return 0, false
		}
	}
	cell, ok := in.fuelGlobalCell()
	if !ok {
		return 0, false
	}
	v := int64(binary.LittleEndian.Uint64(cell))
	if v < 0 {
		return 0, true
	}
	return uint64(v), true
}

// RunWithFuel sets the instance's fuel budget to fuel, invokes export with
// args, and returns the result values along with the remaining fuel balance.
func (in *Instance) RunWithFuel(fuel uint64, export string, args ...uint64) ([]uint64, uint64, error) {
	if err := in.SetFuel(fuel); err != nil {
		return nil, 0, err
	}
	out, err := in.Invoke(export, args...)
	rem, _ := in.RemainingFuel()
	return out, rem, err
}

// normalizeFuelError converts a TrapUnreachable caused by fuel exhaustion into
// ErrOutOfFuel (preserving ordinary guest unreachable traps when fuel > 0).
func (in *Instance) normalizeFuelError(err error) error {
	if err == nil || in == nil {
		return err
	}
	var trapErr *TrapError
	if !errors.As(err, &trapErr) || trapErr.Code != TrapUnreachable {
		return err
	}
	cell, ok := in.fuelGlobalCell()
	if !ok {
		return err
	}
	raw := int64(binary.LittleEndian.Uint64(cell))
	if raw == fuelExhaustedSentinel {
		binary.LittleEndian.PutUint64(cell, 0)
		return fmt.Errorf("%w: %v", ErrOutOfFuel, trapErr)
	}
	return err
}

// ============================================================================
// Pure-Go Wasm Bytecode Fuel Instrumentation Pass
// ============================================================================

type fuelRawSection struct {
	id      byte
	payload []byte
}

func instrumentWasmFuel(data []byte) ([]byte, error) {
	if len(data) < 8 || !bytes.Equal(data[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		return nil, fmt.Errorf("invalid wasm header")
	}
	pos := 8
	var secs []fuelRawSection
	for pos < len(data) {
		id := data[pos]
		pos++
		size, n, err := fuelReadULEB32(data, pos)
		if err != nil {
			return nil, err
		}
		pos += n
		if pos+int(size) > len(data) {
			return nil, fmt.Errorf("section %d truncated", id)
		}
		secs = append(secs, fuelRawSection{id: id, payload: data[pos : pos+int(size)]})
		pos += int(size)
	}

	// Count imported globals and declared local globals to assign the new fuel global index.
	var importedGlobals, localGlobals uint32
	for _, sec := range secs {
		if sec.id == 2 { // import section
			n, err := countImportedGlobals(sec.payload)
			if err != nil {
				return nil, err
			}
			importedGlobals = n
		} else if sec.id == 6 { // global section
			cnt, _, err := fuelReadULEB32(sec.payload, 0)
			if err != nil {
				return nil, err
			}
			localGlobals = cnt
		}
	}
	fuelGlobalIdx := importedGlobals + localGlobals

	// Build updated global section (append mutable i64 global initialized to MaxInt64
	// so _start can run if present; callers set exact budgets via SetFuel).
	var newGlobalPayload []byte
	{
		var buf bytes.Buffer
		fuelAppendULEB32(&buf, localGlobals+1)
		for _, sec := range secs {
			if sec.id == 6 {
				_, n, _ := fuelReadULEB32(sec.payload, 0)
				buf.Write(sec.payload[n:])
				break
			}
		}
		// Append: i64 (0x7e), mut (0x01), i64.const MaxInt64, end (0x0b)
		buf.WriteByte(0x7e)
		buf.WriteByte(0x01)
		buf.WriteByte(0x42)
		fuelAppendSLEB64(&buf, math.MaxInt64)
		buf.WriteByte(0x0b)
		newGlobalPayload = buf.Bytes()
	}

	// Build updated export section (append export "__wago_fuel" kind=global(3) idx=fuelGlobalIdx).
	var newExportPayload []byte
	{
		var buf bytes.Buffer
		var oldCount uint32
		var oldRest []byte
		for _, sec := range secs {
			if sec.id == 7 {
				cnt, n, err := fuelReadULEB32(sec.payload, 0)
				if err != nil {
					return nil, err
				}
				oldCount = cnt
				oldRest = sec.payload[n:]
				break
			}
		}
		fuelAppendULEB32(&buf, oldCount+1)
		buf.Write(oldRest)
		fuelAppendULEB32(&buf, uint32(len(fuelGlobalExportName)))
		buf.WriteString(fuelGlobalExportName)
		buf.WriteByte(0x03) // kind = global
		fuelAppendULEB32(&buf, fuelGlobalIdx)
		newExportPayload = buf.Bytes()
	}

	// Instrument code section: inject fuel check at every function entry and loop header.
	var newCodePayload []byte
	for _, sec := range secs {
		if sec.id == 10 {
			rewritten, err := instrumentCodeSection(sec.payload, fuelGlobalIdx)
			if err != nil {
				return nil, err
			}
			newCodePayload = rewritten
			break
		}
	}

	// Reassemble sections in canonical order (inserting sections 6 and 7 if absent).
	var out bytes.Buffer
	out.Grow(len(data) + len(newGlobalPayload) + len(newExportPayload) + len(newCodePayload) + 64)
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	wroteGlobal := false
	wroteExport := false
	for _, sec := range secs {
		if !wroteGlobal && sec.id > 6 && sec.id != 0 {
			fuelWriteSection(&out, 6, newGlobalPayload)
			wroteGlobal = true
		}
		if !wroteExport && sec.id > 7 && sec.id != 0 {
			fuelWriteSection(&out, 7, newExportPayload)
			wroteExport = true
		}
		switch sec.id {
		case 6:
			fuelWriteSection(&out, 6, newGlobalPayload)
			wroteGlobal = true
		case 7:
			fuelWriteSection(&out, 7, newExportPayload)
			wroteExport = true
		case 10:
			fuelWriteSection(&out, 10, newCodePayload)
		default:
			fuelWriteSection(&out, sec.id, sec.payload)
		}
	}
	if !wroteGlobal {
		fuelWriteSection(&out, 6, newGlobalPayload)
	}
	if !wroteExport {
		fuelWriteSection(&out, 7, newExportPayload)
	}
	return out.Bytes(), nil
}

func countImportedGlobals(payload []byte) (uint32, error) {
	cnt, pos, err := fuelReadULEB32(payload, 0)
	if err != nil {
		return 0, err
	}
	var globals uint32
	for i := uint32(0); i < cnt; i++ {
		// module name
		mlen, n, err := fuelReadULEB32(payload, pos)
		if err != nil {
			return 0, err
		}
		pos += n + int(mlen)
		// field name
		flen, n, err := fuelReadULEB32(payload, pos)
		if err != nil {
			return 0, err
		}
		pos += n + int(flen)
		if pos >= len(payload) {
			return 0, fmt.Errorf("import %d truncated", i)
		}
		kind := payload[pos]
		pos++
		switch kind {
		case 0x00: // func: typeidx
			_, n, err := fuelReadULEB32(payload, pos)
			if err != nil {
				return 0, err
			}
			pos += n
		case 0x01: // table: elemtype + limits
			pos++ // elemtype
			n, err := skipLimits(payload, pos)
			if err != nil {
				return 0, err
			}
			pos += n
		case 0x02: // memory: limits
			n, err := skipLimits(payload, pos)
			if err != nil {
				return 0, err
			}
			pos += n
		case 0x03: // global: valtype + mut
			pos += 2
			globals++
		case 0x04: // tag: attr + typeidx
			pos++
			_, n, err := fuelReadULEB32(payload, pos)
			if err != nil {
				return 0, err
			}
			pos += n
		default:
			return 0, fmt.Errorf("unknown import kind %#x", kind)
		}
	}
	return globals, nil
}

func skipLimits(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return 0, fmt.Errorf("limits truncated")
	}
	start := pos
	flags := data[pos]
	pos++
	_, n, err := fuelReadULEB64(data, pos)
	if err != nil {
		return 0, err
	}
	pos += n
	if flags&0x01 != 0 {
		_, n, err := fuelReadULEB64(data, pos)
		if err != nil {
			return 0, err
		}
		pos += n
	}
	return pos - start, nil
}

func instrumentCodeSection(payload []byte, fuelGlobalIdx uint32) ([]byte, error) {
	cnt, pos, err := fuelReadULEB32(payload, 0)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Grow(len(payload) + int(cnt)*48)
	fuelAppendULEB32(&out, cnt)
	for i := uint32(0); i < cnt; i++ {
		bodySize, n, err := fuelReadULEB32(payload, pos)
		if err != nil {
			return nil, err
		}
		pos += n
		if pos+int(bodySize) > len(payload) {
			return nil, fmt.Errorf("func body %d truncated", i)
		}
		body := payload[pos : pos+int(bodySize)]
		pos += int(bodySize)

		rewritten, err := instrumentFuncBody(body, fuelGlobalIdx)
		if err != nil {
			return nil, fmt.Errorf("func %d: %w", i, err)
		}
		fuelAppendULEB32(&out, uint32(len(rewritten)))
		out.Write(rewritten)
	}
	return out.Bytes(), nil
}

func appendFuelCharge(dst *bytes.Buffer, fuelGlobalIdx uint32, cost int64) {
	if cost <= 0 {
		cost = 1
	}
	if cost == 1 {
		// Fast path for unit cost: global.get $fuel; i64.eqz; if (void) { i64.const -1; global.set $fuel; unreachable } end
		dst.WriteByte(0x23) // global.get
		fuelAppendULEB32(dst, fuelGlobalIdx)
		dst.WriteByte(0x50) // i64.eqz
	} else {
		// global.get $fuel; i64.const cost; i64.lt_u; if (void) { ... } end
		dst.WriteByte(0x23) // global.get
		fuelAppendULEB32(dst, fuelGlobalIdx)
		dst.WriteByte(0x42) // i64.const
		fuelAppendSLEB64(dst, cost)
		dst.WriteByte(0x54) // i64.lt_u
	}
	dst.WriteByte(0x04) // if
	dst.WriteByte(0x40) // void blocktype
	dst.WriteByte(0x42) // i64.const -1
	fuelAppendSLEB64(dst, fuelExhaustedSentinel)
	dst.WriteByte(0x24) // global.set
	fuelAppendULEB32(dst, fuelGlobalIdx)
	dst.WriteByte(0x00) // unreachable
	dst.WriteByte(0x0b) // end if
	// global.get $fuel; i64.const cost; i64.sub; global.set $fuel
	dst.WriteByte(0x23) // global.get
	fuelAppendULEB32(dst, fuelGlobalIdx)
	dst.WriteByte(0x42) // i64.const
	fuelAppendSLEB64(dst, cost)
	dst.WriteByte(0x7d) // i64.sub
	dst.WriteByte(0x24) // global.set
	fuelAppendULEB32(dst, fuelGlobalIdx)
}

func instrumentFuncBody(body []byte, fuelGlobalIdx uint32) ([]byte, error) {
	// Copy local declarations verbatim.
	localDecls, pos, err := fuelReadULEB32(body, 0)
	if err != nil {
		return nil, err
	}
	for i := uint32(0); i < localDecls; i++ {
		_, n, err := fuelReadULEB32(body, pos)
		if err != nil {
			return nil, err
		}
		pos += n
		if pos >= len(body) {
			return nil, fmt.Errorf("local decl truncated")
		}
		vt := body[pos]
		pos++
		if vt == 0x63 || vt == 0x64 { // typed ref (ref null? ht)
			_, n, err := fuelReadSLEB33(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		}
	}

	var out bytes.Buffer
	out.Grow(len(body) + 64)
	out.Write(body[:pos]) // locals header
	// Charge 1 unit at function entry.
	appendFuelCharge(&out, fuelGlobalIdx, 1)

	// Walk instructions and inject a deterministic 1-unit fuel check right after
	// every loop header (0x03 <blocktype>).
	for pos < len(body) {
		opStart := pos
		op := body[pos]
		pos++
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if: blocktype
			n, err := skipBlockType(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			out.Write(body[opStart:pos])
			if op == 0x03 { // loop header -> charge fuel every iteration!
				appendFuelCharge(&out, fuelGlobalIdx, 1)
			}
			continue
		case 0x0c, 0x0d, 0x10, 0x12, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0xd2, 0xd5, 0xd6, 0x08, 0x14, 0x15: // single ULEB
			_, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		case 0x0e: // br_table: vec(labelidx) + default labelidx
			cnt, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			for j := uint32(0); j <= cnt; j++ {
				_, n, err := fuelReadULEB32(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n
			}
		case 0x11, 0x13: // call_indirect, return_call_indirect: typeidx + tableidx
			_, n1, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n1
			_, n2, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n2
		case 0x1c: // select t*
			cnt, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			for j := uint32(0); j < cnt; j++ {
				vt := body[pos]
				pos++
				if vt == 0x63 || vt == 0x64 {
					_, n, err := fuelReadSLEB33(body, pos)
					if err != nil {
						return nil, err
					}
					pos += n
				}
			}
		case 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
			0x30, 0x31, 0x32, 0x33, 0x34, 0x35,
			0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e: // memarg
			align, n1, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n1
			if align&0x40 != 0 { // multi-memory memidx
				_, nm, err := fuelReadULEB32(body, pos)
				if err != nil {
					return nil, err
				}
				pos += nm
			}
			_, n2, err := fuelReadULEB64(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n2
		case 0x3f, 0x40: // memory.size / memory.grow: memidx
			_, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		case 0x41: // i32.const
			_, n, err := fuelReadSLEB33(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		case 0x42: // i64.const
			_, n, err := fuelReadSLEB64(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		case 0x43: // f32.const
			pos += 4
		case 0x44: // f64.const
			pos += 8
		case 0xd0: // ref.null heaptype
			_, n, err := fuelReadSLEB33(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
		case 0xfc: // misc / bulk / table ops
			sub, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			switch sub {
			case 8, 10, 12, 14: // memory.init, memory.copy, table.init, table.copy (2 ULEBs)
				_, n1, err := fuelReadULEB32(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n1
				_, n2, err := fuelReadULEB32(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n2
			case 9, 11, 13, 15, 16, 17: // data.drop, memory.fill, elem.drop, table.grow/size/fill (1 ULEB)
				_, n1, err := fuelReadULEB32(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n1
			}
		case 0xfd: // SIMD prefix
			sub, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			switch {
			case sub <= 11 || sub == 92 || sub == 93: // v128.load* / v128.store (memarg)
				n, err := skipMemArg(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n
			case sub == 12 || sub == 13: // v128.const / i8x16.shuffle (16 bytes)
				pos += 16
			case sub >= 21 && sub <= 34: // extract_lane / replace_lane (1 byte laneidx)
				pos++
			case sub >= 84 && sub <= 91: // v128.load*_lane / v128.store*_lane (memarg + 1 byte laneidx)
				n, err := skipMemArg(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n + 1
			}
		case 0xfe: // Atomics prefix
			sub, n, err := fuelReadULEB32(body, pos)
			if err != nil {
				return nil, err
			}
			pos += n
			if sub == 3 { // atomic.fence (1 zero byte)
				pos++
			} else { // all other atomic ops take a memarg
				n, err := skipMemArg(body, pos)
				if err != nil {
					return nil, err
				}
				pos += n
			}
		}
		if pos > len(body) {
			return nil, fmt.Errorf("instruction %#x truncated", op)
		}
		out.Write(body[opStart:pos])
	}
	return out.Bytes(), nil
}

func skipMemArg(body []byte, pos int) (int, error) {
	start := pos
	align, n1, err := fuelReadULEB32(body, pos)
	if err != nil {
		return 0, err
	}
	pos += n1
	if align&0x40 != 0 { // multi-memory memidx
		_, nm, err := fuelReadULEB32(body, pos)
		if err != nil {
			return 0, err
		}
		pos += nm
	}
	_, n2, err := fuelReadULEB64(body, pos)
	if err != nil {
		return 0, err
	}
	pos += n2
	return pos - start, nil
}

func skipBlockType(body []byte, pos int) (int, error) {
	if pos >= len(body) {
		return 0, fmt.Errorf("blocktype truncated")
	}
	b := body[pos]
	if b == 0x40 || b == 0x7f || b == 0x7e || b == 0x7d || b == 0x7c || b == 0x7b || b == 0x70 || b == 0x6f {
		return 1, nil
	}
	_, n, err := fuelReadSLEB33(body, pos)
	return n, err
}

func fuelWriteSection(out *bytes.Buffer, id byte, payload []byte) {
	out.WriteByte(id)
	fuelAppendULEB32(out, uint32(len(payload)))
	out.Write(payload)
}

func fuelReadULEB32(data []byte, pos int) (uint32, int, error) {
	var r uint32
	var shift uint
	for i := 0; i < 5; i++ {
		if pos+i >= len(data) {
			return 0, 0, fmt.Errorf("EOF in ULEB32")
		}
		b := data[pos+i]
		r |= uint32(b&0x7f) << shift
		if b&0x80 == 0 {
			return r, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, fmt.Errorf("ULEB32 overflow")
}

func fuelReadULEB64(data []byte, pos int) (uint64, int, error) {
	var r uint64
	var shift uint
	for i := 0; i < 10; i++ {
		if pos+i >= len(data) {
			return 0, 0, fmt.Errorf("EOF in ULEB64")
		}
		b := data[pos+i]
		r |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return r, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, fmt.Errorf("ULEB64 overflow")
}

func fuelReadSLEB33(data []byte, pos int) (int64, int, error) {
	var r int64
	var shift uint
	for i := 0; i < 5; i++ {
		if pos+i >= len(data) {
			return 0, 0, fmt.Errorf("EOF in SLEB33")
		}
		b := data[pos+i]
		r |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				r |= -1 << shift
			}
			return r, i + 1, nil
		}
	}
	return 0, 0, fmt.Errorf("SLEB33 overflow")
}

func fuelReadSLEB64(data []byte, pos int) (int64, int, error) {
	var r int64
	var shift uint
	for i := 0; i < 10; i++ {
		if pos+i >= len(data) {
			return 0, 0, fmt.Errorf("EOF in SLEB64")
		}
		b := data[pos+i]
		r |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				r |= -1 << shift
			}
			return r, i + 1, nil
		}
	}
	return 0, 0, fmt.Errorf("SLEB64 overflow")
}

func fuelAppendULEB32(buf *bytes.Buffer, v uint32) {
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

func fuelAppendSLEB64(buf *bytes.Buffer, v int64) {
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
