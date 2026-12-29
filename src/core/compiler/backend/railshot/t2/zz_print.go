// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build !(tinygo && wago_lean)

package t2

import (
	"fmt"
	"strings"
)

var opNames = [...]string{
	OpNop:               "nop",
	OpParam:             "param",
	OpPhi:               "phi",
	OpCopy:              "copy",
	OpHostBase:          "host_base",
	OpHostConstBase:     "host_const_base",
	OpSpillGap:          "spill_gap",
	OpReloadGap:         "reload_gap",
	OpConstI32:          "i32.const",
	OpConstI64:          "i64.const",
	OpConstF32:          "f32.const",
	OpConstF64:          "f64.const",
	OpI32Eqz:            "i32.eqz",
	OpI64Eqz:            "i64.eqz",
	OpI32Clz:            "i32.clz",
	OpI32Ctz:            "i32.ctz",
	OpI32Popcnt:         "i32.popcnt",
	OpI32Bswap:          "i32.bswap",
	OpI64Bswap:          "i64.bswap",
	OpI64Clz:            "i64.clz",
	OpI64Ctz:            "i64.ctz",
	OpI64Popcnt:         "i64.popcnt",
	OpPrefixXor:         "prefix_xor",
	OpI32Add:            "i32.add",
	OpI32Sub:            "i32.sub",
	OpI32Mul:            "i32.mul",
	OpI32Umulh:          "i32.umulh",
	OpI32Smulh:          "i32.smulh",
	OpI32DivS:           "i32.div_s",
	OpI32DivU:           "i32.div_u",
	OpI32RemS:           "i32.rem_s",
	OpI32RemU:           "i32.rem_u",
	OpI32MulDivCheck:    "i32.muldiv_chk",
	OpI32And:            "i32.and",
	OpI32Or:             "i32.or",
	OpI32Xor:            "i32.xor",
	OpI32Shl:            "i32.shl",
	OpI32ShrS:           "i32.shr_s",
	OpI32ShrU:           "i32.shr_u",
	OpI32Rotl:           "i32.rotl",
	OpI32Rotr:           "i32.rotr",
	OpI64Add:            "i64.add",
	OpI64Sub:            "i64.sub",
	OpI64Mul:            "i64.mul",
	OpI64Umulh:          "i64.umulh",
	OpI64Smulh:          "i64.smulh",
	OpI64DivS:           "i64.div_s",
	OpI64DivU:           "i64.div_u",
	OpI64RemS:           "i64.rem_s",
	OpI64RemU:           "i64.rem_u",
	OpI64MulDivCheck:    "i64.muldiv_chk",
	OpI64And:            "i64.and",
	OpI64Or:             "i64.or",
	OpI64Xor:            "i64.xor",
	OpI64Shl:            "i64.shl",
	OpI64ShrS:           "i64.shr_s",
	OpI64ShrU:           "i64.shr_u",
	OpI64Rotl:           "i64.rotl",
	OpI64Rotr:           "i64.rotr",
	OpI32Eq:             "i32.eq",
	OpI32Ne:             "i32.ne",
	OpI32LtS:            "i32.lt_s",
	OpI32LtU:            "i32.lt_u",
	OpI32GtS:            "i32.gt_s",
	OpI32GtU:            "i32.gt_u",
	OpI32LeS:            "i32.le_s",
	OpI32LeU:            "i32.le_u",
	OpI32GeS:            "i32.ge_s",
	OpI32GeU:            "i32.ge_u",
	OpI64Eq:             "i64.eq",
	OpI64Ne:             "i64.ne",
	OpI64LtS:            "i64.lt_s",
	OpI64LtU:            "i64.lt_u",
	OpI64GtS:            "i64.gt_s",
	OpI64GtU:            "i64.gt_u",
	OpI64LeS:            "i64.le_s",
	OpI64LeU:            "i64.le_u",
	OpI64GeS:            "i64.ge_s",
	OpI64GeU:            "i64.ge_u",
	OpF32Abs:            "f32.abs",
	OpF32Neg:            "f32.neg",
	OpF32Ceil:           "f32.ceil",
	OpF32Floor:          "f32.floor",
	OpF32Trunc:          "f32.trunc",
	OpF32Nearest:        "f32.nearest",
	OpF32Sqrt:           "f32.sqrt",
	OpF64Abs:            "f64.abs",
	OpF64Neg:            "f64.neg",
	OpF64Ceil:           "f64.ceil",
	OpF64Floor:          "f64.floor",
	OpF64Trunc:          "f64.trunc",
	OpF64Nearest:        "f64.nearest",
	OpF64Sqrt:           "f64.sqrt",
	OpF32Add:            "f32.add",
	OpF32Sub:            "f32.sub",
	OpF32Mul:            "f32.mul",
	OpF32Div:            "f32.div",
	OpF32Min:            "f32.min",
	OpF32Max:            "f32.max",
	OpF32Copysign:       "f32.copysign",
	OpF64Add:            "f64.add",
	OpF64Sub:            "f64.sub",
	OpF64Mul:            "f64.mul",
	OpF64Div:            "f64.div",
	OpF64Min:            "f64.min",
	OpF64Max:            "f64.max",
	OpF64Copysign:       "f64.copysign",
	OpF32Eq:             "f32.eq",
	OpF32Ne:             "f32.ne",
	OpF32Lt:             "f32.lt",
	OpF32Gt:             "f32.gt",
	OpF32Le:             "f32.le",
	OpF32Ge:             "f32.ge",
	OpF64Eq:             "f64.eq",
	OpF64Ne:             "f64.ne",
	OpF64Lt:             "f64.lt",
	OpF64Gt:             "f64.gt",
	OpF64Le:             "f64.le",
	OpF64Ge:             "f64.ge",
	OpI32WrapI64:        "i32.wrap_i64",
	OpI64ExtendI32S:     "i64.extend_i32_s",
	OpI64ExtendI32U:     "i64.extend_i32_u",
	OpI32Extend8S:       "i32.extend8_s",
	OpI32Extend16S:      "i32.extend16_s",
	OpI64Extend8S:       "i64.extend8_s",
	OpI64Extend16S:      "i64.extend16_s",
	OpI64Extend32S:      "i64.extend32_s",
	OpI32TruncF32S:      "i32.trunc_f32_s",
	OpI32TruncF32U:      "i32.trunc_f32_u",
	OpI32TruncF64S:      "i32.trunc_f64_s",
	OpI32TruncF64U:      "i32.trunc_f64_u",
	OpI64TruncF32S:      "i64.trunc_f32_s",
	OpI64TruncF32U:      "i64.trunc_f32_u",
	OpI64TruncF64S:      "i64.trunc_f64_s",
	OpI64TruncF64U:      "i64.trunc_f64_u",
	OpI32TruncSatF32S:   "i32.trunc_sat_f32_s",
	OpI32TruncSatF32U:   "i32.trunc_sat_f32_u",
	OpI32TruncSatF64S:   "i32.trunc_sat_f64_s",
	OpI32TruncSatF64U:   "i32.trunc_sat_f64_u",
	OpI64TruncSatF32S:   "i64.trunc_sat_f32_s",
	OpI64TruncSatF32U:   "i64.trunc_sat_f32_u",
	OpI64TruncSatF64S:   "i64.trunc_sat_f64_s",
	OpI64TruncSatF64U:   "i64.trunc_sat_f64_u",
	OpF32ConvertI32S:    "f32.convert_i32_s",
	OpF32ConvertI32U:    "f32.convert_i32_u",
	OpF32ConvertI64S:    "f32.convert_i64_s",
	OpF32ConvertI64U:    "f32.convert_i64_u",
	OpF32DemoteF64:      "f32.demote_f64",
	OpF64ConvertI32S:    "f64.convert_i32_s",
	OpF64ConvertI32U:    "f64.convert_i32_u",
	OpF64ConvertI64S:    "f64.convert_i64_s",
	OpF64ConvertI64U:    "f64.convert_i64_u",
	OpF64PromoteF32:     "f64.promote_f32",
	OpI32ReinterpretF32: "i32.reinterpret_f32",
	OpI64ReinterpretF64: "i64.reinterpret_f64",
	OpF32ReinterpretI32: "f32.reinterpret_f32",
	OpF64ReinterpretI64: "f64.reinterpret_i64",
	OpSelect:            "select",
	OpGlobalGet:         "global.get",
	OpGlobalSet:         "global.set",
	OpTableGet:          "table.get",
	OpTableSet:          "table.set",
	OpMemSize:           "memory.size",
	OpMemGrow:           "memory.grow",
	OpLoad:              "load",
	OpStore:             "store",
	OpMemCopy:           "memory.copy",
	OpMemFill:           "memory.fill",
	OpCall:              "call",
	OpCallIndirect:      "call_indirect",
	OpTailCall:          "return_call",
	OpResult:            "call_result",
	OpReturn:            "return_multi",
	OpUnreachable:       "unreachable",
	OpThrow:             "throw",
	OpGCV6Decode:        "gc.decode",
	OpGCV6AsNonNull:     "gc.as_non_null",
	OpGCV6ArrayLen:      "gc.array_len",
	OpGCV6BoundsCheck:   "gc.bounds_chk",
	OpGCV6StructGet:     "gc.struct_get",
	OpGCV6StructSet:     "gc.struct_set",
	OpGCV6ArrayLoad:     "gc.array_load",
	OpGCV6ElemAddr:      "gc.elem_addr",
	OpGCV6RefTest:       "gc.ref_test",
	OpGCV6RefCast:       "gc.ref_cast",
	OpGCV6TypeHeader:    "gc.type_header",
	OpGCV6StructAlloc:   "gc.struct_alloc",
	OpGCV6ArrayAlloc:    "gc.array_alloc",
	OpGCV6RefFunc:       "gc.ref_func",
	OpConstV128:         "v128.const",
	OpV128Unary:         "v128.unary",
	OpV128Binary:        "v128.binary",
	OpV128Ternary:       "v128.ternary",
}

func (op Op) String() string {
	if int(op) < len(opNames) && opNames[op] != "" {
		return opNames[op]
	}
	return fmt.Sprintf("op(%d)", op)
}

func (t MachineType) String() string {
	switch t {
	case MtNone:
		return "void"
	case MtI32:
		return "i32"
	case MtI64:
		return "i64"
	case MtF32:
		return "f32"
	case MtF64:
		return "f64"
	case MtV128:
		return "v128"
	default:
		return fmt.Sprintf("mt(%d)", t)
	}
}

// String renders a deterministic, human-readable textual dump of Func for
// debugging and golden-IR snapshot tests.
func (f *Func) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "func(params=%d, locals=%d) -> %s {\n", f.NParams, f.NLocals, f.ResultType)
	order := f.RPO
	if len(order) == 0 {
		for i := range f.Blocks {
			order = append(order, uint16(i))
		}
	}
	for _, bid := range order {
		b := &f.Blocks[bid]
		fmt.Fprintf(&sb, "b%d", bid)
		if b.IsLoopHdr {
			fmt.Fprintf(&sb, " [loop d=%d]", b.LoopDepth)
		} else if b.LoopDepth > 0 {
			fmt.Fprintf(&sb, " [d=%d]", b.LoopDepth)
		}
		if len(b.Preds) > 0 {
			sb.WriteString(" preds=(")
			for i, p := range b.Preds {
				if i > 0 {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "b%d", p)
			}
			sb.WriteByte(')')
		}
		sb.WriteString(":\n")
		for _, nid := range b.Phis {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			pd := &f.Phis[nd.Arg0]
			fmt.Fprintf(&sb, "  v%d:%s = phi(", nid, nd.Typ)
			for k := uint16(0); k < pd.InCount; k++ {
				if k > 0 {
					sb.WriteString(", ")
				}
				in := f.PhiInputs[pd.InStart+uint32(k)]
				fmt.Fprintf(&sb, "b%d:v%d", in.Pred, in.Val)
			}
			sb.WriteByte(')')
			writeLoc(&sb, nd)
			sb.WriteByte('\n')
		}
		for _, nid := range b.Nodes {
			nd := &f.Nodes[nid]
			if nd.Dead {
				continue
			}
			sb.WriteString("  ")
			if nd.Op.HasResult() && nd.Typ != MtNone {
				fmt.Fprintf(&sb, "v%d:%s = ", nid, nd.Typ)
			}
			sb.WriteString(nd.Op.String())
			switch {
			case nd.Op == OpParam:
				fmt.Fprintf(&sb, " #%d", nd.Imm32)
			case nd.Op.IsConst():
				fmt.Fprintf(&sb, " %#x", nd.Imm64)
			default:
				args, n, extra := f.NodeArgs(nd)
				for i := 0; i < n; i++ {
					fmt.Fprintf(&sb, " v%d", args[i])
				}
				for _, ev := range extra {
					fmt.Fprintf(&sb, " v%d", ev)
				}
				if nd.Op == OpLoad || nd.Op == OpStore || nd.Op == OpGlobalGet || nd.Op == OpGlobalSet || nd.Op == OpCall || nd.Op == OpCallIndirect {
					fmt.Fprintf(&sb, " imm=%d", nd.Imm32)
				}
			}
			writeLoc(&sb, nd)
			sb.WriteByte('\n')
		}
		switch b.Term {
		case TermJump:
			fmt.Fprintf(&sb, "  jmp b%d\n", b.Succ0)
		case TermBranch:
			fmt.Fprintf(&sb, "  br v%d ? b%d : b%d\n", b.TermCond, b.Succ0, b.Succ1)
		case TermBrTable:
			fmt.Fprintf(&sb, "  br_table v%d default=b%d [", b.TermCond, b.Succ0)
			for k := uint32(0); k < b.TableCount; k++ {
				if k > 0 {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "b%d", f.TableTargets[b.TableStart+k])
			}
			sb.WriteString("]\n")
		case TermReturn:
			if b.TermCond != NoVal {
				fmt.Fprintf(&sb, "  ret v%d\n", b.TermCond)
			} else {
				sb.WriteString("  ret\n")
			}
		case TermTrap:
			sb.WriteString("  trap\n")
		case TermTailCall:
			sb.WriteString("  tail_call\n")
		}
	}
	sb.WriteString("}\n")
	return sb.String()
}

func writeLoc(sb *strings.Builder, nd *Node) {
	if nd.PhysReg != RegNone {
		fmt.Fprintf(sb, " @r%d", nd.PhysReg)
	} else if nd.HomeSlot != NoSlot {
		fmt.Fprintf(sb, " @s%d", nd.HomeSlot)
	} else if nd.Remat {
		sb.WriteString(" @remat")
	}
}
