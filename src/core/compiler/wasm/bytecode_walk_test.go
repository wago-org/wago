package wasm

import "testing"

func TestImmediateFreeInstructionKindMatchesDecodeTable(t *testing.T) {
	for op := range opcodeTable {
		want := immediateFreeOpcode(byte(op))
		got, ok := ImmediateFreeInstructionKind(byte(op))
		if ok != (want != InstrInvalid) || got != want {
			t.Fatalf("opcode %#x: kind = %v, %v; want %v, %v", op, got, ok, want, want != InstrInvalid)
		}
		if !ok {
			continue
		}
		imm, err := ClassifyInstructionImmediate(NewReader(nil), byte(op))
		if err != nil {
			t.Fatalf("opcode %#x fast classification: %v", op, err)
		}
		if imm.Kind != want {
			t.Fatalf("opcode %#x classified as %v, want %v", op, imm.Kind, want)
		}
	}
}

func TestSkipInstructionImmediateRepresentativeFormats(t *testing.T) {
	cases := []struct {
		name string
		op   byte
		imm  []byte
	}{
		{"blocktype void", 0x02, []byte{0x40}},
		{"call", 0x10, []byte{0x2a}},
		{"call_indirect", 0x11, []byte{0x01, 0x00}},
		{"br_table", 0x0e, []byte{0x02, 0x00, 0x01, 0x02}},
		{"memarg", 0x28, []byte{0x02, 0x80, 0x01}},
		{"memory.grow", 0x40, []byte{0x00}},
		{"fc trunc_sat", 0xfc, []byte{0x00}},
		{"fc memory.copy", 0xfc, []byte{0x0a, 0x00, 0x00}},
		{"fd v128.const", 0xfd, append([]byte{0x0c}, make([]byte, 16)...)},
		{"fb ref.test heaptype", 0xfb, []byte{0x14, 0x6e}},
		{"fb ref.test nullable heaptype", 0xfb, []byte{0x15, 0x6e}},
		{"fb br_on_cast", 0xfb, []byte{0x18, 0x03, 0x00, 0x6e, 0x6d}},
		{"fb br_on_cast_fail", 0xfb, []byte{0x19, 0x03, 0x00, 0x6e, 0x6d}},
		{"try_table", 0x1f, []byte{0x40, 0x01, 0x00, 0x00, 0x00}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReader(tc.imm)
			if err := SkipInstructionImmediate(r, tc.op); err != nil {
				t.Fatalf("SkipInstructionImmediate: %v", err)
			}
			if r.HasNext() {
				t.Fatalf("reader left %d byte(s)", r.BytesLeft())
			}
		})
	}
}

func TestClassifyInstructionImmediateRepresentativeFamilies(t *testing.T) {
	cases := []struct {
		name   string
		op     byte
		imm    []byte
		kind   InstrKind
		idx    uint32
		sub    uint32
		mem    bool
		bulk   bool
		prefix byte
	}{
		{"call", 0x10, []byte{0x2a}, InstrCall, 42, 0, false, false, 0},
		{"local.get", 0x20, []byte{0x01}, InstrLocalGet, 1, 0, false, false, 0},
		{"global.set", 0x24, []byte{0x02}, InstrGlobalSet, 2, 0, false, false, 0},
		{"i32.load", 0x28, []byte{0x02, 0x00}, InstrI32Load, 0, 0, true, false, 0},
		{"memory.grow", 0x40, []byte{0x00}, InstrMemoryGrow, 0, 0, true, false, 0},
		{"fc memory.copy", 0xfc, []byte{0x0a, 0x00, 0x00}, InstrMemoryCopy, 0, 10, true, true, 0xfc},
		{"fc memory.fill", 0xfc, []byte{0x0b, 0x00}, InstrMemoryFill, 0, 11, true, true, 0xfc},
		{"fd v128.load", 0xfd, []byte{0x00, 0x04, 0x00}, InstrV128Load, 0, 0, true, false, 0xfd},
		{"fe i32.atomic.load", 0xfe, []byte{0x10, 0x02, 0x00}, InstrI32AtomicLoad, 0, 0x10, true, false, 0xfe},
		{"fb br_on_cast", 0xfb, []byte{0x18, 0x03, 0x07, 0x6e, 0x6d}, InstrBrOnCast, 7, 0x18, false, false, 0xfb},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReader(tc.imm)
			imm, err := ClassifyInstructionImmediate(r, tc.op)
			if err != nil {
				t.Fatalf("ClassifyInstructionImmediate: %v", err)
			}
			if r.HasNext() {
				t.Fatalf("reader left %d byte(s)", r.BytesLeft())
			}
			if imm.Kind != tc.kind || imm.Index != tc.idx || imm.Subopcode != tc.sub || imm.Prefix != tc.prefix || imm.TouchesMemory != tc.mem || imm.UsesBulkMemory != tc.bulk {
				t.Fatalf("classify = %+v, want kind=%v idx=%d sub=%d prefix=%#x mem=%v bulk=%v", imm, tc.kind, tc.idx, tc.sub, tc.prefix, tc.mem, tc.bulk)
			}
		})
	}
}

func TestClassifyInstructionImmediateReportsGCHeapType(t *testing.T) {
	for _, tc := range []struct {
		name      string
		immediate []byte
		kind      InstrKind
		nullable  bool
		exact     bool
		heap      AbsHeapType
	}{
		{name: "ref.test", immediate: []byte{20, byte(HeapI31)}, kind: InstrRefTest, heap: HeapI31},
		{name: "ref.test nullable", immediate: []byte{21, byte(HeapAny)}, kind: InstrRefTest, nullable: true, heap: HeapAny},
		{name: "ref.cast", immediate: []byte{22, byte(HeapStruct)}, kind: InstrRefCast, heap: HeapStruct},
		{name: "ref.cast nullable", immediate: []byte{23, byte(HeapArray)}, kind: InstrRefCast, nullable: true, heap: HeapArray},
		{name: "ref.cast exact", immediate: []byte{22, 0x62, 0x01}, kind: InstrRefCast, heap: 0, exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imm, err := ClassifyInstructionImmediate(NewReader(tc.immediate), 0xfb)
			heapMatches := imm.HeapType.Kind() == HeapAbs && imm.HeapType.Abs() == tc.heap
			if tc.exact {
				heapMatches = imm.HeapType.Kind() == HeapTypeIndex && imm.HeapType.Type().Index == 1
			}
			if err != nil || imm.Kind != tc.kind || !imm.HasHeapType || !heapMatches || imm.Cast.SourceNullable != tc.exact || (imm.Subopcode == 21 || imm.Subopcode == 23) != tc.nullable {
				t.Fatalf("classify=%+v err=%v", imm, err)
			}
		})
	}
}

func TestClassifyInstructionImmediateReportsGCBranchCastTypes(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  byte
		kind InstrKind
	}{
		{name: "br_on_cast", sub: 24, kind: InstrBrOnCast},
		{name: "br_on_cast_fail", sub: 25, kind: InstrBrOnCastFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imm, err := ClassifyInstructionImmediate(NewReader([]byte{tc.sub, 3, 7, byte(HeapAny), byte(HeapEq)}), 0xfb)
			if err != nil || imm.Kind != tc.kind || imm.Index != 7 || !imm.Cast.SourceNullable || !imm.Cast.TargetNullable ||
				!imm.HasHeapType || imm.HeapType.Kind() != HeapAbs || imm.HeapType.Abs() != HeapAny ||
				!imm.HasHeapType2 || imm.HeapType2.Kind() != HeapAbs || imm.HeapType2.Abs() != HeapEq {
				t.Fatalf("classify=%+v err=%v", imm, err)
			}
		})
	}
}

func TestClassifyInstructionImmediateReportsMemargMetadata(t *testing.T) {
	var imm InstructionImmediate
	r := NewReader([]byte{0x02, 0x80, 0x01}) // align=2, offset=128
	if err := ClassifyInstructionImmediateIntoWithMemarg64(r, 0x28, &imm, false); err != nil {
		t.Fatal(err)
	}
	if imm.Kind != InstrI32Load || imm.MemAlign != 2 || imm.MemOffset != 128 || !imm.TouchesMemory {
		t.Fatalf("memory32 memarg metadata = %+v", imm)
	}

	// A width-aware walker must retain offsets beyond memory32's immediate range.
	r = NewReader([]byte{0x03, 0x80, 0x80, 0x80, 0x80, 0x10}) // align=3, offset=2^32
	if err := ClassifyInstructionImmediateIntoWithMemarg64(r, 0x29, &imm, true); err != nil {
		t.Fatal(err)
	}
	if imm.Kind != InstrI64Load || imm.MemAlign != 3 || imm.MemOffset != 1<<32 {
		t.Fatalf("memory64 memarg metadata = %+v", imm)
	}

	r = NewReader([]byte{0x01}) // memory index 1
	if err := ClassifyInstructionImmediateIntoWithFeatures(r, 0x3f, &imm, false, true); err != nil {
		t.Fatal(err)
	}
	if imm.Kind != InstrMemorySize || imm.Index != 1 || !imm.TouchesMemory {
		t.Fatalf("multi-memory immediate metadata = %+v", imm)
	}
}

func TestSkipInstructionImmediateRejectsMalformedVectors(t *testing.T) {
	cases := []struct {
		name string
		op   byte
		imm  []byte
	}{
		{"truncated br_table", 0x0e, []byte{0x01, 0x00}},
		{"truncated try_table catch", 0x1f, []byte{0x40, 0x01, 0x00, 0x00}},
		{"invalid br_on_cast flags", 0xfb, []byte{0x18, 0x04, 0x00, 0x6e, 0x6d}},
		{"invalid br_on_cast_fail flags", 0xfb, []byte{0x19, 0x04, 0x00, 0x6e, 0x6d}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := SkipInstructionImmediate(NewReader(tc.imm), tc.op); err == nil {
				t.Fatal("SkipInstructionImmediate succeeded, want error")
			}
		})
	}
}

func TestSkipInstructionImmediateGCRefTestRejectsExactHeapMarker(t *testing.T) {
	for _, sub := range []byte{0x14, 0x15} {
		if err := SkipInstructionImmediate(NewReader([]byte{sub, 0x62, 0x00}), 0xfb); err == nil {
			t.Fatalf("SkipInstructionImmediate ref.test subop %#x succeeded with exact heap marker, want error", sub)
		}
	}
}

func TestShortScalarMemargClassificationMatchesDecoder(t *testing.T) {
	for _, memory64 := range []bool{false, true} {
		widths := fixedMemargWidths(memory64)
		for _, multi := range []bool{false, true} {
			widths.multiMemory = multi
			for op := byte(0x28); op <= 0x3e; op++ {
				for align := byte(0); align < 64; align++ {
					for offset := byte(0); offset < 128; offset++ {
						data := []byte{align, offset, 0x0b}
						r := ReaderFrom(data)
						got := InstructionImmediate{HasMemIndex: true, MemIndex: 17, HasHeapType: true, TouchesMemory: false}
						err := classifyInstructionImmediateIntoWithWidths(&r, op, &got, &widths, multi)
						slow := reader{data: data}
						var want InstructionImmediate
						_, wantErr := classifyExprOpAfterOpcodeWithWidths(&slow, op, &want, widths, multi)
						if err != nil || wantErr != nil || got != want || r.pos != slow.pos {
							t.Fatalf("op=%x align=%d offset=%d memory64=%v multi=%v got=%+v want=%+v err=%v/%v pos=%d/%d", op, align, offset, memory64, multi, got, want, err, wantErr, r.pos, slow.pos)
						}
					}
				}
			}
		}
	}
}

func TestIndexedOpcodeDescriptorParity(t *testing.T) {
	for _, tt := range []struct {
		op      byte
		kind    InstrKind
		indexed int
	}{
		{0x0d, InstrBrIf, 1}, {0x20, InstrLocalGet, 1}, {0xd6, InstrBrOnNonNull, 1},
		{0x11, InstrCallIndirect, 2}, {0x13, InstrReturnCallIndirect, 2},
	} {
		encoded := []byte{tt.op, 0xac, 0x02}
		if tt.indexed == 2 {
			encoded = append(encoded, 0x7f)
		}
		for size := 1; size <= len(encoded); size++ {
			data := encoded[:size]
			wantOK := size == len(encoded)
			full := reader{data: data}
			ins, decodeErr := decodeInstructionWithMemargWidths(&full, 0, fixedMemargWidths(false))
			var v funcValidator
			fast := reader{data: data}
			var op directOp
			directErr := v.decodeDirectOp(&fast, fixedMemargWidths(false), false, &op)
			walk := ReaderFrom(data[1:])
			imm, walkErr := ClassifyInstructionImmediate(&walk, tt.op)
			skip := ReaderFrom(data[1:])
			skipErr := SkipInstructionImmediate(&skip, tt.op)
			if (decodeErr == nil) != wantOK || (directErr == nil) != wantOK || (walkErr == nil) != wantOK || (skipErr == nil) != wantOK || full.pos != fast.pos || full.pos-1 != walk.pos || walk.pos != skip.pos {
				t.Fatalf("opcode %x len %d: decode=%v direct=%v walk=%v skip=%v", tt.op, size, decodeErr, directErr, walkErr, skipErr)
			}
			if wantOK && (ins.Kind != tt.kind || op.instr.Kind != ins.Kind || imm.Kind != ins.Kind || ins.Index != 300 || op.instr.Index != ins.Index || imm.Index != ins.Index || op.instr.Index2 != ins.Index2 || imm.Index2 != ins.Index2) {
				t.Fatalf("opcode %x decoded as %+v, %+v, %+v", tt.op, ins, op.instr, imm)
			}
		}
	}
}
