// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

import (
	"os"
	"testing"

	"github.com/wago-org/wago/src/core/compiler/wasm"
)

func TestOptimizeAndRegAllocAllTargets(t *testing.T) {
	// Module with:
	// f0: memcpy-like loop (dst, src, n) -> () — tests VecPlan CopyPlan matching + regalloc
	// f1: memset-like loop (dst, val, n) -> () — tests VecPlan FillPlan matching + regalloc
	// f2: arithmetic + div/rem + if/else + nested counted loop — tests full T2/T3 pipeline
	t3v := []byte{0x60, 0x03, 0x7f, 0x7f, 0x7f, 0x00}
	t2r := []byte{0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f}

	// f0: for (i = 0; i < n; i++) mem.store8(dst+i, mem.load8_u(src+i))
	f0 := []byte{
		0x01, 0x01, 0x7f, // local 3 = i
		0x02, 0x40, // block
		0x03, 0x40, // loop
		0x20, 0x03, 0x20, 0x02, 0x4f, // i >=u n
		0x0d, 0x01, // br_if 1
		0x20, 0x00, 0x20, 0x03, 0x6a, // dst + i
		0x20, 0x01, 0x20, 0x03, 0x6a, // src + i
		0x2d, 0x00, 0x00, // i32.load8_u
		0x3a, 0x00, 0x00, // i32.store8
		0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03, // i++
		0x0c, 0x00, // br 0
		0x0b, 0x0b, 0x0b,
	}

	// f1: for (i = 0; i < n; i++) mem.store32(dst + (i<<2), val)
	f1 := []byte{
		0x01, 0x01, 0x7f, // local 3 = i
		0x02, 0x40, // block
		0x03, 0x40, // loop
		0x20, 0x03, 0x20, 0x02, 0x4f, // i >=u n
		0x0d, 0x01, // br_if 1
		0x20, 0x00, 0x20, 0x03, 0x41, 0x02, 0x74, 0x6a, // dst + (i << 2)
		0x20, 0x01, // val
		0x36, 0x02, 0x00, // i32.store
		0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03, // i++
		0x0c, 0x00, // br 0
		0x0b, 0x0b, 0x0b,
	}

	// f2: complex scalar loop with const div/rem, branch folding, and memory
	f2 := []byte{
		0x01, 0x02, 0x7f, // local 2 = sum, local 3 = i
		0x02, 0x40,
		0x03, 0x40,
		0x20, 0x03, 0x20, 0x00, 0x4f,
		0x0d, 0x01,
		// sum += (i * 7) / 3 + (i % 5) + load(i<<2)
		0x20, 0x02,
		0x20, 0x03, 0x41, 0x07, 0x6c, 0x41, 0x03, 0x6e, // (i*7)/u 3
		0x6a,
		0x20, 0x03, 0x41, 0x05, 0x70, // i %u 5
		0x6a,
		0x20, 0x03, 0x41, 0x02, 0x74, 0x28, 0x02, 0x00, // load(i<<2)
		0x6a,
		0x21, 0x02,
		0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03,
		0x0c, 0x00,
		0x0b, 0x0b,
		0x20, 0x02, 0x20, 0x01, 0x6a,
		0x0b,
	}

	raw := buildModuleWasm(
		[][]byte{t3v, t2r},
		[][]byte{{0x00}, {0x00}, {0x01}},
		[][]byte{{0x00, 0x01}},
		nil,
		[][]byte{f0, f1, f2},
	)
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}

	for _, tgt := range []*Target{&TargetAMD64, &TargetARM64, &TargetRISCV64} {
		for _, fastTier := range []bool{true, false} {
			for fIdx := range m.Code {
				fn, err := buildFuncForTest(t, tgt, m, fIdx, true)
				if err != nil {
					t.Fatalf("target=%s f=%d fast=%v Build: %v", tgt.Arch, fIdx, fastTier, err)
				}
				err = fn.Optimize(&OptimizeConfig{
					Module:       m,
					FuncIdx:      fIdx,
					BodyLen:      len(m.Code[fIdx].BodyBytes),
					GuardMode:    true,
					FastTier:     fastTier,
					VerifyPasses: true,
				})
				if err != nil {
					t.Fatalf("target=%s f=%d fast=%v Optimize: %v\n%s", tgt.Arch, fIdx, fastTier, err, fn.String())
				}
				if !fn.RegAllocated {
					t.Fatalf("target=%s f=%d fast=%v: expected RegAllocated=true", tgt.Arch, fIdx, fastTier)
				}
				// Verify every live allocated register is within the target's valid bank!
				for i := range fn.Nodes {
					nd := &fn.Nodes[i]
					if nd.Dead || nd.PhysReg == RegNone {
						continue
					}
					maxR := tgt.Regs.MaxGP
					if nd.Typ.IsFPBank() {
						maxR = tgt.Regs.MaxFP
					}
					if int(nd.PhysReg) >= maxR {
						t.Fatalf("target=%s f=%d: v%d assigned out-of-range reg %d (max %d)", tgt.Arch, fIdx, i, nd.PhysReg, maxR)
					}
				}
				// Verify VecPlan matching on f0 (Copy) and f1 (Fill) in Tier 3 full mode.
				if !fastTier && (fIdx == 0 || fIdx == 1) {
					matched := false
					for _, bid := range fn.RPO {
						if vp := fn.VecPlanFor(bid); vp != nil {
							if fIdx == 0 && vp.Kind == VecCopy {
								matched = true
							}
							if fIdx == 1 && vp.Kind == VecFill {
								matched = true
							}
						}
					}
					if !matched {
						t.Fatalf("target=%s f=%d: expected VecPlan match (Copy/Fill), got none:\n%s", tgt.Arch, fIdx, fn.String())
					}
				}
				ReleaseFunc(fn)
			}
		}
	}
}

func TestOptimizeRealCorpusAllTargetsVerify(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../corpus/workloads/applications/sqlite3/sqlite3.wasm")
	if err != nil {
		t.Skipf("sqlite3 corpus fixture not present: %v", err)
	}
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule(sqlite3): %v", err)
	}
	reuse := AcquireFunc()
	defer ReleaseFunc(reuse)
	for _, tgt := range []*Target{&TargetAMD64, &TargetARM64, &TargetRISCV64} {
		optimized := 0
		for i := range m.Code {
			if optimized >= 200 {
				break
			}
			ft, ok := m.LocalFuncType(i)
			if !ok {
				continue
			}
			var localTypes []MachineType
			for _, pt := range ft.Params {
				localTypes = append(localTypes, MachineTypeOf(pt))
			}
			for _, lr := range m.Code[i].Locals.Runs {
				mt := MachineTypeOf(lr.Type)
				for range lr.Count {
					localTypes = append(localTypes, mt)
				}
			}
			fn, err := Build(&BuildConfig{
				Target:        tgt,
				Module:        m,
				FuncIdx:       i,
				FuncType:      ft,
				LocalTypes:    localTypes,
				Body:          m.Code[i].BodyBytes,
				AllowInline:   true,
				RegABIEnabled: true,
				Reuse:         reuse,
			})
			if err != nil {
				continue
			}
			fn.ComputeRPO()
			if len(fn.RPO) > 512 {
				continue
			}
			err = fn.Optimize(&OptimizeConfig{
				Module:       m,
				FuncIdx:      i,
				BodyLen:      len(m.Code[i].BodyBytes),
				GuardMode:    true,
				FastTier:     optimized%2 == 0,
				VerifyPasses: true,
			})
			if err != nil {
				t.Fatalf("sqlite3 target=%s func=%d Optimize+Verify failed: %v", tgt.Arch, i, err)
			}
			optimized++
		}
		if optimized < 100 {
			t.Fatalf("target=%s: expected >= 100 optimized sqlite3 funcs, got %d", tgt.Arch, optimized)
		}
		t.Logf("target=%s: built, optimized, regalloc'd & strictly verified %d sqlite3 functions!", tgt.Arch, optimized)
	}
}

func TestFoldSafeLoadOffsetsPreservesScaledIndex(t *testing.T) {
	// Regression test: foldSafeLoadOffsets must NOT fold `i + K` into `off` on
	// a MemScaledIdxFlag load (where Arg0 is multiplied by 1<<scale at runtime).
	f := AcquireFunc()
	defer ReleaseFunc(f)
	f.Target = &TargetAMD64
	f.NParams = 1
	f.ResultType = MtI32
	// v0 = param0 (i), v1 = const 1, v2 = i + 1, v3 = load[scaled](base=0, idx=v2, scale=2, off=8)
	// Effective address is 0 + ((i + 1) << 2) + 8 = (i << 2) + 12 (NOT (i << 2) + 9!).
	f.Nodes = []Node{
		{Op: OpParam, Typ: MtI32, Block: 0, Imm32: 0, HomeSlot: NoSlot},
		{Op: OpConstI32, Typ: MtI32, Block: 0, Imm64: 1, HomeSlot: NoSlot},
		{Op: OpI32Add, Typ: MtI32, Block: 0, Arg0: 0, Arg1: 1, HomeSlot: NoSlot},
		{Op: OpLoad, Typ: MtI32, Block: 0, Arg0: 2, Arg1: NoVal, Arg2: NoVal, Sub: MemI32 | MemScaledIdxFlag, Imm32: 8, Imm64: 2, HomeSlot: NoSlot},
	}
	f.Blocks = []Block{{
		ID:       0,
		Nodes:    []uint16{0, 1, 2, 3},
		Term:     TermReturn,
		TermCond: 3,
		Succ0:    NoBlock,
		Succ1:    NoBlock,
	}}
	f.OpFlags = FlagMem
	f.ComputeRPO()

	f.foldSafeLoadOffsets()

	ld := &f.Nodes[3]
	if ld.Arg0 != 2 || ld.Imm32 != 8 {
		t.Fatalf("foldSafeLoadOffsets corrupted scaled load: got Arg0=v%d Imm32=%d, want Arg0=v2 Imm32=8", ld.Arg0, ld.Imm32)
	}
}

func TestFastRegAllocPopulatesLoopLiveMasksAMD64(t *testing.T) {
	// Regression test: fastMode (!denseLiveness) regalloc on AMD64 must still
	// compute LoopLiveGP/LoopLiveFP and set RegAllocated=true so AVX2 SIMD
	// pre-loops never clobber live outer registers.
	t2r := []byte{0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f}
	// for (i = 0; i < n; i++) sum += load(i<<2)
	body := []byte{
		0x01, 0x02, 0x7f, // local 2 = sum, local 3 = i
		0x02, 0x40,
		0x03, 0x40,
		0x20, 0x03, 0x20, 0x00, 0x4f,
		0x0d, 0x01,
		0x20, 0x02,
		0x20, 0x03, 0x41, 0x02, 0x74, 0x28, 0x02, 0x00,
		0x6a, 0x21, 0x02,
		0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03,
		0x0c, 0x00,
		0x0b, 0x0b,
		0x20, 0x02, 0x20, 0x01, 0x6a,
		0x0b,
	}
	raw := buildModuleWasm([][]byte{t2r}, [][]byte{{0x00}}, [][]byte{{0x00, 0x01}}, nil, [][]byte{body})
	m, err := wasm.DecodeModule(raw)
	if err != nil {
		t.Fatalf("DecodeModule: %v", err)
	}
	fn, err := buildFuncForTest(t, &TargetAMD64, m, 0, true)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer ReleaseFunc(fn)
	if err := fn.RunRegAlloc(0, 0, 0, nil, false, nil, true, true); err != nil {
		t.Fatalf("RunRegAlloc(fastMode=true): %v", err)
	}
	if !fn.RegAllocated {
		t.Fatalf("expected RegAllocated=true in fastMode")
	}
	foundHdr := false
	for _, bid := range fn.RPO {
		b := &fn.Blocks[bid]
		if b.IsLoopHdr {
			foundHdr = true
			if b.LoopLiveGP == 0 {
				t.Fatalf("loop header B%d has LoopLiveGP=0 in fastMode regalloc", bid)
			}
		}
	}
	if !foundHdr {
		t.Fatalf("expected at least one loop header")
	}
}
