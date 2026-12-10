// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package wago

import (
	"encoding/binary"
	goruntime "runtime"
	"unsafe"

	"github.com/wago-org/wago/src/core/compiler/wasm"
	"github.com/wago-org/wago/src/core/runtime"
	"github.com/wago-org/wago/src/core/runtime/abi"
)

// computeV6LeafNoCalls classifies each local function for direct native entry:
//   0: may call functions or has unbounded loops (use CallWithHostBasePrepared bounded=false)
//   1: pure leaf with general loops, never parks into Go (use CallPrepared)
//   2: straight-line bounded leaf with zero loops and zero parks (use CallPreparedBounded)
//   3: pure leaf with a single counted loop bounded by param 0 (use CallPreparedBounded when 0 <= arg0 <= 4096)
//   4: call-free GC function with non-nested counted loop(s) bounded by param 0 (use CallWithHostBasePrepared bounded=true when 0 <= arg0 <= 4096)
func computeV6LeafNoCalls(m *wasm.Module) []uint8 {
	if m == nil || len(m.Code) == 0 {
		return nil
	}
	imported := uint32(m.ImportedFuncCount())
	var loopFreeState [32]int8 // 0=unchecked, 1=loop+call free, -1=not
	isLoopFree := func(li int) bool {
		if li < 0 || li >= len(m.Code) || li >= len(loopFreeState) {
			return false
		}
		if loopFreeState[li] == 0 {
			if wasmBodyIsLoopCallFree(m.Code[li].BodyBytes) {
				loopFreeState[li] = 1
			} else {
				loopFreeState[li] = -1
			}
		}
		return loopFreeState[li] == 1
	}
	out := make([]uint8, len(m.Code))
	for i := range m.Exports {
		if m.Exports[i].Index.Kind != wasm.ExternFunc {
			continue
		}
		fidx := m.Exports[i].Index.Index
		if fidx < imported {
			continue
		}
		li := int(fidx - imported)
		if li < len(m.Code) && out[li] == 0 {
			out[li] = wasmBodyLeafKind(m.Code[li].BodyBytes, imported, isLoopFree)
		}
	}
	return out
}

// fastReadU32 decodes an unsigned LEB128 u32 directly from body[i:] with a
// single-byte inline fast path (covers >99% of Wasm immediates).
func fastReadU32(body []byte, i int) (uint32, int, bool) {
	if i >= len(body) {
		return 0, i, false
	}
	b := body[i]
	if b < 0x80 {
		return uint32(b), i + 1, true
	}
	v := uint32(b & 0x7f)
	shift := uint(7)
	i++
	for i < len(body) && shift < 35 {
		b = body[i]
		i++
		v |= uint32(b&0x7f) << shift
		if b < 0x80 {
			return v, i, true
		}
		shift += 7
	}
	return 0, i, false
}

// fastSkipLEB skips a LEB128 immediate (s33, u32, i32, i64, u64) with a
// single-byte fast path.
func fastSkipLEB(body []byte, i int) (int, bool) {
	if i >= len(body) {
		return i, false
	}
	if body[i] < 0x80 {
		return i + 1, true
	}
	i++
	for i < len(body) {
		b := body[i]
		i++
		if b < 0x80 {
			return i, true
		}
	}
	return i, false
}

// fastReadI32 decodes a signed LEB128 i32 with a single-byte fast path.
func fastReadI32(body []byte, i int) (int32, int, bool) {
	if i >= len(body) {
		return 0, i, false
	}
	b := body[i]
	if b < 0x80 {
		if b&0x40 != 0 {
			return int32(b) | ^int32(0x7f), i + 1, true
		}
		return int32(b), i + 1, true
	}
	var v int32
	var shift uint
	for i < len(body) && shift < 35 {
		b = body[i]
		i++
		v |= int32(b&0x7f) << shift
		shift += 7
		if b < 0x80 {
			if shift < 32 && (b&0x40) != 0 {
				v |= ^int32(0) << shift
			}
			return v, i, true
		}
	}
	return 0, i, false
}

func wasmBodyIsLoopCallFree(body []byte) bool {
	if len(body) == 0 || len(body) > 512 {
		return false
	}
	i, n := 0, len(body)
	for i < n {
		op := body[i]
		i++
		var ok bool
		switch op {
		case 0x03, // loop
			0x06, 0x07, 0x08, 0x09, 0x0A, // throw/try/catch
			0x10, 0x11, 0x12, 0x13, 0x14, 0x15, // calls
			0x1F,       // try_table
			0x25, 0x26, // table.get/set
			0x40,             // memory.grow
			0xFC, 0xFD, 0xFE: // misc/simd/threads
			return false
		case 0x02, 0x04, 0x0C, 0x0D, 0x20, 0x21, 0x22, 0x23, 0x24, 0x3F, 0x41, 0x42, 0xD0, 0xD2:
			if i, ok = fastSkipLEB(body, i); !ok {
				return false
			}
		case 0x0E: // br_table
			var cnt uint32
			if cnt, i, ok = fastReadU32(body, i); !ok {
				return false
			}
			for j := uint32(0); j <= cnt; j++ {
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			}
		case 0x1C: // select t*
			return false
		case 0x43:
			i += 4
			if i > n {
				return false
			}
		case 0x44:
			i += 8
			if i > n {
				return false
			}
		case 0xFB:
			var sub uint32
			if sub, i, ok = fastReadU32(body, i); !ok {
				return false
			}
			switch sub {
			case 0, 1, 6, 7, 11, 12, 13, 14, 16, 20, 21, 22, 23:
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			case 2, 3, 4, 5, 8, 9, 10, 17, 18, 19:
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			case 15, 26, 27, 28, 29, 30:
			case 24, 25:
				i++ // flags byte
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			default:
				return false
			}
		default:
			if op >= 0x28 && op <= 0x3E {
				var flags uint32
				if flags, i, ok = fastReadU32(body, i); !ok {
					return false
				}
				if flags&0x40 != 0 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return false
					}
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return false
				}
			}
		}
	}
	return true
}

func wasmBodyLeafKind(body []byte, imported uint32, isLoopFree func(int) bool) uint8 {
	if len(body) == 0 {
		return 0
	}
	hasParkingGC := false
	hasAnyGC := false
	loopCount := 0
	countedLoopCount := 0
	loopDepth := 0
	nestedLoop := false
	branchInLoop := 0
	incLocal := -1
	incCount := 0
	backedgeIdx := -1
	backedgeOK := false
	topGuardIdx := -1
	topGuardOK := false
	param0Written := false
	var negInitMask uint64
	var w0, w1, w2, w3 uint32 // sliding window of last 4 opcodes/imms: (op << 24) | imm
	i, n := 0, len(body)
	for i < n {
		op := body[i]
		i++
		var ok bool
		var winImm uint32
		switch op {
		case 0x10: // direct call: bounded if target is a loop-free, call-free local helper
			var target uint32
			if target, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if target < imported || isLoopFree == nil || !isLoopFree(int(target-imported)) {
				return 0
			}
			hasParkingGC = true
			hasAnyGC = true
			winImm = target
		case 0x06, 0x07, 0x08, 0x09, 0x0A, // throw / try / catch
			0x11, 0x12, 0x13, 0x14, 0x15, // call_indirect / return_call* / call_ref
			0x1F,       // try_table
			0x25, 0x26, // table.get / table.set
			0x40,             // memory.grow
			0xFC, 0xFD, 0xFE: // misc / simd / threads
			return 0
		case 0xFB: // v6 GC ops
			hasAnyGC = true
			var sub uint32
			if sub, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			switch sub {
			case 0, 1, 6, 7, 14: // struct.new, struct.new_default, array.new, array.new_default, array.set
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 5, 8: // struct.set, array.new_fixed
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 2, 3, 4: // struct.get / get_s / get_u
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 11, 12, 13: // array.get / get_s / get_u
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 15, 27, 28, 29, 30: // array.len, extern.convert_any, ref.i31, i31.get_s/u
			case 20, 21, 22, 23: // ref.test / ref.test_null / ref.cast / ref.cast_null
				hasParkingGC = true
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			case 17, 18, 26: // array.copy, array.fill, any.convert_extern
				hasParkingGC = true
				if sub == 17 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return 0
					}
					if i, ok = fastSkipLEB(body, i); !ok {
						return 0
					}
				} else if sub == 18 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return 0
					}
				}
			default:
				return 0
			}
			winImm = sub
		case 0x03: // loop
			if i, ok = fastSkipLEB(body, i); !ok {
				return 0
			}
			loopCount++
			if loopDepth > 0 {
				nestedLoop = true
			} else {
				branchInLoop = 0
				incLocal = -1
				incCount = 0
				backedgeIdx = -1
				backedgeOK = false
				topGuardIdx = -1
				topGuardOK = false
			}
			loopDepth++
		case 0x02, 0x04: // block / if
			if i, ok = fastSkipLEB(body, i); !ok {
				return 0
			}
			if op == 0x04 && loopDepth == 1 {
				w1Bound := w1 == (0x20<<24|0) || ((w1>>24) == 0x41 && (w1&0x00FFFFFF) <= 4096)
				w0Bound := w0 == (0x20<<24|0) || ((w0>>24) == 0x41 && (w0&0x00FFFFFF) <= 4096)
				if w1Bound && (w2>>24) == 0x20 && (w3>>24) == 0x4a {
					topGuardIdx = int(w2 & 0x00FFFFFF)
					topGuardOK = true
				} else if w0Bound && (w1>>24) == 0x20 && (w2>>24) == 0x4c && (w3>>24) == 0x45 {
					topGuardIdx = int(w1 & 0x00FFFFFF)
					topGuardOK = true
				}
			}
			if loopDepth > 0 {
				loopDepth++
			}
		case 0x0b: // end
			if loopDepth > 0 {
				loopDepth--
				if loopDepth == 0 {
					if branchInLoop == 1 && backedgeOK && incCount == 1 && incLocal == backedgeIdx &&
						backedgeIdx > 0 && backedgeIdx < 64 && negInitMask&(1<<backedgeIdx) == 0 {
						countedLoopCount++
					}
				}
			}
		case 0x0C, 0x0D: // br, br_if
			var lbl uint32
			if lbl, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if loopDepth > 0 {
				if loopDepth == 1 && op == 0x0D && lbl == 0 {
					branchInLoop++
					cmpOp := byte(w3 >> 24)
					w1Bound := w1 == (0x20<<24|0) || ((w1>>24) == 0x41 && (w1&0x00FFFFFF) <= 4096)
					w2Bound := w2 == (0x20<<24|0) || ((w2>>24) == 0x41 && (w2&0x00FFFFFF) <= 4096)
					if w1Bound && ((w2>>24) == 0x20 || (w2>>24) == 0x22) && (cmpOp == 0x4a || cmpOp == 0x4b || cmpOp == 0x4e) {
						backedgeIdx = int(w2 & 0x00FFFFFF)
						backedgeOK = true
					} else if ((w1>>24) == 0x20 || (w1>>24) == 0x22) && w2Bound && (cmpOp == 0x48 || cmpOp == 0x49 || cmpOp == 0x4c) {
						backedgeIdx = int(w1 & 0x00FFFFFF)
						backedgeOK = true
					}
				} else if loopDepth == 2 && op == 0x0C && lbl == 1 && topGuardOK {
					branchInLoop++
					backedgeIdx = topGuardIdx
					backedgeOK = true
				} else if int(lbl) >= loopDepth-1 {
					branchInLoop += 2
				}
			}
			winImm = lbl
		case 0x20, 0x21, 0x22, 0x23, 0x24, 0x3F: // local.*, global.*, memory.size
			if op == 0x23 || op == 0x24 {
				hasAnyGC = true
			}
			var imm uint32
			if imm, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			if (op == 0x21 || op == 0x22) && imm == 0 {
				param0Written = true
			}
			if loopDepth == 0 && (op == 0x21 || op == 0x22) && imm > 0 && imm < 64 {
				if (w3>>24) != 0x41 || (w3&0x00800000) != 0 {
					negInitMask |= 1 << imm
				} else {
					negInitMask &^= 1 << imm
				}
			}
			if (loopDepth == 1 || (loopDepth == 2 && topGuardOK)) && (op == 0x21 || op == 0x22) && imm > 0 {
				if w1 == (0x20<<24|imm) && w2 == (0x41<<24|1) && (w3>>24) == 0x6a {
					incLocal = int(imm)
					incCount++
				} else if int(imm) == incLocal {
					incCount += 2
				}
			} else if loopDepth > 1 && (op == 0x21 || op == 0x22) && int(imm) == incLocal {
				incCount += 2
			}
			winImm = imm
		case 0x0E: // br_table
			var cnt uint32
			if cnt, i, ok = fastReadU32(body, i); !ok {
				return 0
			}
			for j := uint32(0); j <= cnt; j++ {
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			}
			if loopDepth > 0 {
				branchInLoop += 2
			}
			winImm = cnt
		case 0x1C: // select t*
			return 0
		case 0x41: // i32.const
			var v int32
			if v, i, ok = fastReadI32(body, i); !ok {
				return 0
			}
			if v < 0 {
				winImm = 0x00800000
			} else if v > 0x007FFFFF {
				winImm = 0x007FFFFF
			} else {
				winImm = uint32(v)
			}
		case 0x42, 0xD0, 0xD2: // i64.const, ref.null, ref.func
			if i, ok = fastSkipLEB(body, i); !ok {
				return 0
			}
		case 0x43: // f32.const
			i += 4
			if i > n {
				return 0
			}
		case 0x44: // f64.const
			i += 8
			if i > n {
				return 0
			}
		default:
			if op >= 0x28 && op <= 0x3E { // memory load/store
				var flags uint32
				if flags, i, ok = fastReadU32(body, i); !ok {
					return 0
				}
				if flags&0x40 != 0 {
					if i, ok = fastSkipLEB(body, i); !ok {
						return 0
					}
				}
				if i, ok = fastSkipLEB(body, i); !ok {
					return 0
				}
			}
		}
		w0, w1, w2 = w1, w2, w3
		w3 = (uint32(op) << 24) | (winImm & 0x00FFFFFF)
	}
	if loopCount == 0 {
		if hasParkingGC {
			return 4
		}
		if !hasAnyGC {
			return 5
		}
		return 2
	}
	if !nestedLoop && !param0Written && countedLoopCount == loopCount && loopCount <= 4 {
		if hasParkingGC {
			return 4
		}
		if !hasAnyGC {
			return 6
		}
		return 3
	}
	if hasParkingGC {
		return 0
	}
	return 1
}

// tryInvokeCachedV6GC is a low-overhead direct Invoke fast path for standalone
// v6 WasmGC instances with no Go host imports and numeric (i32/i64) signatures.
// It preserves Store.EnterNative()/LeaveNative() handshake safety (Invariant 12)
// and exact GC frame-root collection while bypassing invokeEntry/resourceCleanup.
func (in *Instance) tryInvokeCachedV6GC(export string, args []uint64) ([]uint64, error, bool) {
	if in.rt != nil || len(in.syncHosts) != 0 || in.c == nil {
		return nil, nil, false
	}
	hasV6GC := in.gc != nil && in.gc.V6Store() != nil
	hasGCFrameRoots := hasV6GC && in.syncMode && in.c.genericGCFrameRoots() != nil && in.gc.CollectsOnAllocation()
	if hasV6GC {
		if !hasGCFrameRoots && len(in.c.v6LeafNoCalls) == 0 {
			return nil, nil, false
		}
	} else if in.gc != nil || len(in.c.v6LeafNoCalls) == 0 {
		return nil, nil, false
	}
	if (in.refStore != nil && !in.refStore.private) || in.needsAtomicWaitContext() || hasHostInvocationBindings() {
		return nil, nil, false
	}
	state := in.pluginState.Load()
	if state == nil || state.invokeMu.state.shared != &in.invocationState.word || state.guestStorageBorrow.Load() != 0 {
		return nil, nil, false
	}
	if !in.invocationState.word.CompareAndSwap(0, instanceFastAdmission) {
		return nil, nil, false
	}

	ic := &in.ic[0]
	if !ic.valid || !sameExportName(ic.export, export) {
		ic = in.findInvokeCache(export)
	}
	if ic == nil || !ic.valid || ic.v6FastState == 2 || len(args) != int(ic.paramSlots) {
		in.invocationState.word.Store(0)
		return nil, nil, false
	}
	if ic.v6FastState == 0 {
		if ic.li < 0 || ic.li >= len(in.c.Funcs) || ic.li >= len(in.c.Entry) ||
			ic.paramSlots > 4 || ic.resultSlots > 1 ||
			ic.hasFuncRefParams || ic.hasFuncRefResults {
			ic.v6FastState = 2
			in.invocationState.word.Store(0)
			return nil, nil, false
		}
		sig := in.c.Funcs[ic.li]
		if (referenceSignaturesBuilt && (hasReferenceValType(sig.Params) || hasReferenceValType(sig.Results))) ||
			(guardedGrowthForImage && guardedMemoryGrowEntry(in.c.InternalEntry[ic.li])) ||
			len(in.serArgs) < int(ic.paramSlots)*8 || len(in.results) < int(ic.resultSlots)*8 ||
			(hasV6GC && len(in.ctrl) < runtime.HostCtrlFrameBytes) || len(in.trap) < 4 {
			ic.v6FastState = 2
			in.invocationState.word.Store(0)
			return nil, nil, false
		}
		var wideMask uint8
		for i, pt := range sig.Params {
			if pt == ValI64 || pt == ValF64 {
				wideMask |= 1 << uint(i)
			} else if pt != ValI32 && pt != ValF32 {
				ic.v6FastState = 2
				in.invocationState.word.Store(0)
				return nil, nil, false
			}
		}
		resWide := false
		for _, rt := range sig.Results {
			if rt == ValI64 || rt == ValF64 {
				resWide = true
			} else if rt != ValI32 && rt != ValF32 {
				ic.v6FastState = 2
				in.invocationState.word.Store(0)
				return nil, nil, false
			}
		}
		ic.scalarWideMask = wideMask
		ic.scalarResultWide = resWide
		ic.v6FastState = 1
	}

	var leafKind uint8
	if ic.li < len(in.c.v6LeafNoCalls) {
		leafKind = in.c.v6LeafNoCalls[ic.li]
	}
	pureNoGC := leafKind == 5 || (leafKind == 6 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 4096)))
	if hasV6GC && !hasGCFrameRoots && !pureNoGC {
		in.invocationState.word.Store(0)
		return nil, nil, false
	}
	if !hasV6GC && leafKind != 2 && leafKind != 5 && !((leafKind == 3 || leafKind == 6) && len(args) >= 1 && int32(args[0]) >= 0 && int32(args[0]) <= 4096) {
		in.invocationState.word.Store(0)
		return nil, nil, false
	}

	// Marshal scalar args directly into in.serArgs.
	wideMask := ic.scalarWideMask
	for i := range args {
		if wideMask&(1<<uint(i)) != 0 {
			binary.LittleEndian.PutUint64(in.serArgs[i*8:], args[i])
		} else {
			binary.LittleEndian.PutUint64(in.serArgs[i*8:], uint64(uint32(args[i])))
		}
	}

	entry := in.base + uintptr(in.c.Entry[ic.li])
	if !in.v6StackFenceSet {
		in.jm.SetStackFence(in.eng.StackLimit())
		in.v6StackFenceSet = true
	}
	var err error
	if hasV6GC && pureNoGC {
		// Pure numeric bounded leaf with zero 0xFB GC opcodes and zero globals:
		// touches zero cage memory, zero WasmRefs, and zero MutatorCtx fields.
		err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
	} else if hasV6GC {
		st := in.gc.V6Store()
		st.EnterNative()
		switch leafKind {
		case 2:
			err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
		case 3:
			if len(args) >= 1 && int32(args[0]) >= 0 && int32(args[0]) <= 4096 {
				err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
			} else {
				err = in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
			}
		case 1:
			err = in.eng.CallPrepared(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
		default:
			if in.v6Dispatch == nil {
				if err := runtime.InitHostCtrlFrame(in.ctrl); err != nil {
					st.LeaveNative()
					in.invocationState.word.Store(0)
					return nil, err, true
				}
				in.jm.SetCustomCtx(uintptr(unsafe.Pointer(&in.ctrl[0])))
				*(*uint64)(unsafe.Pointer(in.jm.LinMemBase() - abi.TrapCellPtrOffset)) = uint64(offHeapSlicePtr(in.trap))
				in.v6Activation = hostLoopActivation{
					root:                        in,
					ctrl:                        offHeapSlicePtr(in.ctrl),
					state:                       state,
					parkedNativeContextReusable: true,
				}
				in.v6Dispatch = in.v6Activation.dispatch
			} else if in.v6Activation.state != state {
				in.v6Activation.ctrl = offHeapSlicePtr(in.ctrl)
				in.v6Activation.state = state
				in.v6Activation.invocation = hostInvocationContext{}
			}
			bounded := leafKind == 4 && (len(args) == 0 || (int32(args[0]) >= 0 && int32(args[0]) <= 4096))
			err = in.eng.CallWithHostBasePrepared(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results, in.ctrl, in.v6Dispatch, bounded)
		}
		st.LeaveNativeCleanBoundary()
	} else {
		err = in.eng.CallPreparedBounded(entry, in.serArgs, in.jm.LinMemBase(), in.trap, in.results)
	}
	goruntime.KeepAlive(in)
	goruntime.KeepAlive(in.c)

	if err != nil {
		err = in.decorateTrap(err)
		in.invocationState.word.Store(0)
		return nil, err, true
	}

	var out []uint64
	if ic.resultSlots == 1 {
		out = in.resultVals[:1]
		if ic.scalarResultWide {
			out[0] = binary.LittleEndian.Uint64(in.results)
		} else {
			out[0] = uint64(binary.LittleEndian.Uint32(in.results))
		}
	}
	in.invocationState.word.Store(0)
	return out, nil, true
}
