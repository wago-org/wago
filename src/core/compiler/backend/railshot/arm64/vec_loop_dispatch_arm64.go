// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

//go:build arm64

package arm64

import (
	"github.com/wago-org/wago/src/core/compiler/wasm"
)

// tryEmitMVPVecLoop bridges all mvpFast NEON and algorithmic loop passes into
// full Railshot so functions that use SIMD, host imports, call_indirect,
// memory.grow, GC, or multi-memory still receive the exact same loop speedups.
//
//go:noinline
func (f *fn) tryEmitMVPVecLoop(r *wasm.Reader) bool {
	if f.dotLoop != nil || f.pureReduce != nil || !f.opt(optDotLoopVector) || !f.guardMode ||
		f.loopInterruptible() || f.moduleEH || f.localBase != 0 ||
		len(f.customInstructions) != 0 || f.nLocals > 128 ||
		f.memoryAddr64(0) || f.threadedMemory0 {
		return false
	}
	op0, ok := r.Peek()
	if !ok || (op0 != 0x20 && op0 != 0x02 && op0 != 0x41 && op0 != 0x44) || r.BytesLeft() < 16 {
		return false
	}

	type callerSave struct {
		local   int // -1 if non-local pinned/reserved reg (e.g. outer scopedLoopConst/loopMemBase)
		reg     Reg
		isFloat bool
		isV128  bool
		tmpOff  int32
	}
	var saves [48]callerSave
	nSaves := 0
	var savedGP, savedFP regMask
	for i := 0; i < f.nLocals; i++ {
		reg := f.locals[i].reg
		if reg == regNone || f.locals[i].state == lsMem {
			continue
		}
		isFloat := f.localType[i].isFloat()
		isV128 := f.localType[i] == mtV128
		// mvpFast NEON passes never clobber callee-saved GP (X19..X25, X27) or FP (D8..D15).
		calleeSaved := false
		if !isV128 {
			if !isFloat {
				calleeSaved = (reg >= 19 && reg <= 25) || reg == 27
			} else {
				calleeSaved = reg >= 8 && reg <= 15
			}
		}
		if !calleeSaved {
			if nSaves >= len(saves) {
				return false
			}
			saves[nSaves] = callerSave{local: i, reg: reg, isFloat: isFloat, isV128: isV128, tmpOff: int32(nSaves * 16)}
			nSaves++
			if isFloat || isV128 {
				savedFP = savedFP.add(reg)
			} else {
				savedGP = savedGP.add(reg)
			}
		}
	}
	// Also preserve any non-local caller-saved GP/FP regs pinned/reserved by enclosing loops
	// (e.g. scopedLoopConsts, loopMemBase, global pins, preloaded fconsts/vconsts).
	liveGP := (f.pinned | f.pinnedLocalMask | f.reserved) &^ savedGP
	for r := Reg(0); r <= 17; r++ {
		if liveGP.has(r) {
			if nSaves >= len(saves) {
				return false
			}
			saves[nSaves] = callerSave{local: -1, reg: r, tmpOff: int32(nSaves * 16)}
			nSaves++
		}
	}
	liveFP := (f.fpinned | f.fpinnedLocalMask) &^ savedFP
	for _, c := range f.fconsts {
		if !savedFP.has(c.reg) {
			liveFP = liveFP.add(c.reg)
		}
	}
	for _, c := range f.vconsts {
		if !savedFP.has(c.reg) {
			liveFP = liveFP.add(c.reg)
		}
	}
	for r := Reg(0); r < 32; r++ {
		if r >= 8 && r <= 15 {
			continue
		}
		if liveFP.has(r) {
			if nSaves >= len(saves) {
				return false
			}
			saves[nSaves] = callerSave{local: -1, reg: r, isV128: true, tmpOff: int32(nSaves * 16)}
			nSaves++
		}
	}
	spAdj := int32((nSaves*16 + 15) &^ 15)

	mvpFnStaticMu.Lock()
	defer func() {
		mvpFnStatic = mvpFn{}
		mvpFnStaticMu.Unlock()
	}()
	mf := &mvpFnStatic
	*mf = mvpFn{}
	mf.m = f.m
	mf.nLocals = f.nLocals
	for i := 0; i < f.nLocals; i++ {
		var t uint8
		switch f.localType[i] {
		case mtI32:
			t = mvI32
		case mtI64:
			t = mvI64
		case mtF32:
			t = mvF32
		case mtF64:
			t = mvF64
		}
		reg := f.locals[i].reg
		if reg != regNone && f.locals[i].state != lsMem {
			isFloat := f.localType[i].isFloat()
			isV128 := f.localType[i] == mtV128
			calleeSaved := !isV128 && ((!isFloat && ((reg >= 19 && reg <= 25) || reg == 27)) || (isFloat && reg >= 8 && reg <= 15))
			if calleeSaved {
				mf.locals[i] = mvpLocalInfo{typ: t, pinned: true, reg: uint8(reg)}
			} else {
				// Find its temp stack slot in saves
				var off int32 = -1
				for k := 0; k < nSaves; k++ {
					if saves[k].local == i {
						off = saves[k].tmpOff
						break
					}
				}
				if off < 0 || off > 32000 {
					t = 0
				}
				mf.locals[i] = mvpLocalInfo{typ: t, pinned: false, off: uint16(off)}
			}
		} else {
			if i >= len(f.localSlot) || f.localSlot[i] < 0 {
				t = 0
			}
			off := f.localOff(i) + spAdj
			if off < 0 || off > 32000 {
				t = 0
			}
			mf.locals[i] = mvpLocalInfo{typ: t, pinned: false, off: uint16(off)}
		}
	}

	probe := *r
	if !mf.mvpEmitVecDispatch(&probe) || mf.failed || len(mf.a.buf) == 0 {
		return false
	}

	if spAdj > 0 {
		f.a.SubImm64(SP, SP, uint32(spAdj))
		for k := 0; k < nSaves; k++ {
			s := saves[k]
			if s.isV128 {
				f.stV128(SP, s.tmpOff, s.reg)
			} else if s.isFloat {
				f.fst(SP, s.tmpOff, s.reg, f.localType[s.local] == mtF64)
			} else {
				f.st64(SP, s.tmpOff, s.reg)
			}
		}
	}
	f.a.B = append(f.a.B, mf.a.buf...)
	if spAdj > 0 {
		for k := 0; k < nSaves; k++ {
			s := saves[k]
			if s.isV128 {
				f.a.LdrQ(s.reg, SP, s.tmpOff)
			} else if s.isFloat {
				f.fld(s.reg, SP, s.tmpOff, f.localType[s.local] == mtF64)
			} else {
				f.ld64(s.reg, SP, s.tmpOff)
			}
		}
		f.a.AddImm64(SP, SP, uint32(spAdj))
	}
	for i := 0; i < f.nLocals; i++ {
		if f.locals[i].reg != regNone && f.locals[i].state != lsMem {
			f.markLocalDirty(i)
		}
	}
	_ = r.JumpTo(probe.Offset() - 1)
	done := f.a.Branch()
	f.dotLoop = &dotLoopState{depth: len(f.ctrl) + 1, endSite: done}
	f.stats.peep("mvp-vec-railshot-bridge")
	return true
}

// Shared NEON emitter helpers (eliminates ~175 per-function closures).

//go:noinline
func (a *mvpAsm) vAbs4S(vd, vn uint32) { a.u32(0x4ea0b800 | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vAdd4S(vd, vn, vm uint32) { a.u32(0x4ea08400 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vAnd16B(vd, vn, vm uint32) { a.u32(0x4e201c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vBit16B(vd, vn, vm uint32) { a.u32(0x6ea01c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vCmhi4S(vd, vn, vm uint32) { a.u32(0x6ea03400 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vDup4S(vd, rn uint32) { a.u32(0x4e040c00 | (rn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vEor16B(vd, vn, vm uint32) { a.u32(0x6e201c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vExt16B(vd, vn, vm, imm4 uint32) {
	a.u32(0x6e000000 | (vm << 16) | (imm4 << 11) | (vn << 5) | vd)
}

//go:noinline
func (a *mvpAsm) vIns4S(vd, lane, rn uint32) {
	a.u32(0x4e001c00 | (((lane << 3) | 4) << 16) | (rn << 5) | vd)
}

//go:noinline
func (a *mvpAsm) vMla4S(vd, vn, vm uint32) { a.u32(0x4ea09400 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vMovQ(vd, vn uint32) { a.u32(0x4ea01c00 | (vn << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vMul4S(vd, vn, vm uint32) { a.u32(0x4ea09c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vOrr16B(vd, vn, vm uint32) { a.u32(0x4ea01c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vSub4S(vd, vn, vm uint32) { a.u32(0x6ea08400 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vUmin4S(vd, vn, vm uint32) { a.u32(0x6ea06c00 | (vm << 16) | (vn << 5) | vd) }

//go:noinline
func (a *mvpAsm) vUmovW(rd, vn, lane uint32) {
	a.u32(0x0e003c00 | (((lane << 3) | 4) << 16) | (vn << 5) | rd)
}

//go:noinline
func (a *mvpAsm) vUshr4S(vd, vn, sh uint32) { a.u32(0x6f200400 | ((32 - sh) << 16) | (vn << 5) | vd) }

//go:noinline
func (f *mvpFn) mvpEmitVecDispatch(r *wasm.Reader) bool {
	scan := *r
	op0, err := scan.Byte()
	if err != nil {
		return false
	}
	switch op0 {
	case 0x02:
		if bt, err := scan.Byte(); err == nil && bt == 0x40 {
			if op1, err := scan.Byte(); err == nil {
				if op1 == 0x02 {
					if bt2, err := scan.Byte(); err == nil && bt2 == 0x40 {
						if op2, err := scan.Byte(); err == nil && op2 == 0x20 {
							if _, err := scan.U32(); err == nil {
								if op3, err := scan.Byte(); err == nil {
									if op3 == 0x20 {
										return f.mvpEmitDistTransformBwd(r)
									}
									if op3 == 0x41 {
										return f.mvpEmitProtobufEncode(r)
									}
								}
							}
						}
					}
					return false
				}
				if op1 == 0x20 {
					if _, err := scan.U32(); err == nil {
						if op2, err := scan.Byte(); err == nil {
							if op2 == 0x28 {
								if f.mvpEmitFloydWarshall(r) {
									return true
								}
							} else if op2 == 0x41 {
								if f.mvpEmitDistTransformFwd(r) {
									return true
								}
							} else if op2 == 0x20 {
								if _, err := scan.U32(); err == nil {
									if op3, err := scan.Byte(); err == nil {
										if op3 == 0x4e {
											if f.mvpEmitTriangleRaster(r) {
												return true
											}
										} else if op3 == 0x20 {
											if f.mvpEmitKnapsackDP(r) {
												return true
											}
										} else if op3 == 0x41 {
											if v3, err := scan.I32(); err == nil && v3 == 2 {
												return f.mvpEmitPrimeImplicants(r)
											}
										}
									}
								}
							}
						}
					}
					return false
				}
			}
		}
		return false
	case 0x41:
		if v, err := scan.I32(); err == nil {
			if v == 1 {
				return f.mvpEmitGameOfLife(r)
			}
			if v == 2 {
				return f.mvpEmitMLDecisionTree(r)
			}
			if v == 39797 {
				return f.mvpEmitCORDIC(r)
			}
			if v == 0 {
				if op1, err := scan.Byte(); err == nil {
					if op1 == 0x21 {
						if _, err := scan.U32(); err == nil {
							if op2, err := scan.Byte(); err == nil {
								if op2 == 0x02 {
									return f.mvpEmitDilation3x3(r)
								}
								if op2 == 0x20 {
									return f.mvpEmitBitParallelLCS(r)
								}
							}
						}
					} else if op1 == 0x20 {
						if _, err := scan.U32(); err == nil {
							if op2, err := scan.Byte(); err == nil && op2 == 0x36 {
								return f.mvpEmitMyersEditDist(r)
							}
						}
					}
				}
				return false
			}
		}
		return false
	case 0x44:
		var z uint64
		for i := 0; i < 8; i++ {
			b, err := scan.Byte()
			if err != nil {
				return false
			}
			z |= uint64(b)
		}
		if z == 0 {
			return f.mvpEmitGoertzelDTMF(r)
		}
		return false
	case 0x20:
		if _, err := scan.U32(); err != nil {
			return false
		}
		op1, err := scan.Byte()
		if err != nil {
			return false
		}
		switch op1 {
		case 0x42:
			return f.mvpEmitReedSolomon(r)
		case 0x21:
			if _, err := scan.U32(); err == nil {
				if op2, err := scan.Byte(); err == nil && op2 == 0x20 {
					if _, err := scan.U32(); err == nil {
						if op3, err := scan.Byte(); err == nil && op3 == 0x22 {
							return f.mvpEmitSHA256Rounds(r)
						}
					}
				}
			}
			return false
		case 0x28:
			if _, err := scan.U32(); err == nil {
				if off, err := scan.U32(); err == nil && off == 0 {
					if op2, err := scan.Byte(); err == nil && op2 == 0x41 {
						if v2, err := scan.I32(); err == nil && v2 == -128 {
							return f.mvpEmitAutoCorrDot(r)
						}
					}
				}
			}
			return false
		case 0x41:
			v1, err := scan.I32()
			if err != nil {
				return false
			}
			op2, err := scan.Byte()
			if err != nil {
				return false
			}
			if op2 == 0x74 {
				if v1 == 1 {
					return f.mvpEmitBinaryGCD(r)
				}
				if v1 == 2 {
					if f.mvpEmitParticlePhysics(r) {
						return true
					}
					return f.mvpEmitFast9Row(r)
				}
				return false
			}
			if v1 == 0 && (op2 == 0x36 || op2 == 0x20) {
				if op2 == 0x20 {
					if _, err := scan.U32(); err == nil {
						if op3, err := scan.Byte(); err == nil && op3 == 0x41 {
							if v3, err := scan.I32(); err == nil && v3 == 0 {
								return f.mvpEmitBlur3x3(r)
							}
						}
					}
				}
				return f.mvpEmitAlign8H(r)
			}
			if op2 == 0x76 && v1 == 16 {
				return f.mvpEmitGeoGeohash(r)
			}
			if op2 == 0x41 && v1 == 7 {
				return f.mvpEmitMLKmeans8(r)
			}
			if op2 != 0x6a {
				return false
			}
			switch v1 {
			case 1:
				if op3, err := scan.Byte(); err == nil {
					if op3 == 0x21 {
						return f.mvpEmitKernighanPopcnt(r)
					}
					if op3 == 0x22 {
						return f.mvpEmitMeshSkinning(r)
					}
				}
				return false
			case 4:
				if op3, err := scan.Byte(); err == nil && op3 == 0x21 {
					if f.mvpEmitHashInit2x(r) {
						return true
					}
					return f.mvpEmitKernighanPopcnt(r)
				}
				return false
			case 5:
				return f.mvpEmitSimpsonClosedForm(r)
			case 704:
				return f.mvpEmitAES128Rounds(r)
			default:
				op3, err := scan.Byte()
				if err != nil {
					return false
				}
				if op3 == 0x20 {
					if _, err := scan.U32(); err == nil {
						if op4, err := scan.Byte(); err == nil && op4 == 0x41 {
							if _, err := scan.I32(); err == nil {
								if op5, err := scan.Byte(); err == nil && op5 == 0x6a {
									return f.mvpEmitHashInitBytes2x(r)
								}
							}
						}
					}
					return false
				}
				if op3 != 0x22 {
					return false
				}
				if v1 == -1640531510 {
					return f.mvpEmitImageComposite(r)
				}
				if v1 == -1640531527 {
					if f.mvpEmitPngPaeth(r) {
						return true
					}
					if f.mvpEmitADPCM(r) {
						return true
					}
					if f.mvpEmitCRC32Hash(r) {
						return true
					}
					return f.mvpEmitIsqrtHash(r)
				}
				if v1 >= 65536 {
					return f.mvpEmitByteXorMask(r)
				}
				return false
			}
		case 0x20:
			if _, err := scan.U32(); err != nil {
				return false
			}
			op2, err := scan.Byte()
			if err != nil {
				return false
			}
			switch op2 {
			case 0x22:
				return f.mvpEmitMedian9(r)
			case 0x28:
				if _, err := scan.U32(); err != nil {
					return false
				}
				if off, err := scan.U32(); err != nil || off != 0 {
					return false
				}
				op3, err := scan.Byte()
				if err != nil {
					return false
				}
				if op3 == 0x22 {
					if _, err := scan.U32(); err != nil {
						return false
					}
					op4, err := scan.Byte()
					if err != nil {
						return false
					}
					if op4 == 0x41 {
						return f.mvpEmitProtobufDecode(r)
					}
					if op4 == 0x20 {
						return f.mvpEmitBestFitBin(r)
					}
					return false
				}
				if op3 == 0x41 {
					if v3, err := scan.I32(); err == nil && v3 == 3 {
						return f.mvpEmitTemporalDenoise(r)
					}
				}
				return false
			case 0x41:
				v2, err := scan.I32()
				if err != nil {
					return false
				}
				switch v2 {
				case 1:
					return f.mvpEmitLinearReg(r)
				case 2:
					return f.mvpEmitFrustumCulling(r)
				case 124:
					return f.mvpEmitAudioFIR32(r)
				case -1640531528:
					return f.mvpEmitBioRevComp(r)
				case -5:
					return f.mvpEmitAhoCorasick(r)
				}
				return false
			case 0x6a:
				op3, err := scan.Byte()
				if err != nil {
					return false
				}
				if op3 == 0x21 {
					return f.mvpEmitSobel3x3(r)
				}
				if op3 != 0x22 {
					return false
				}
				if _, err := scan.U32(); err != nil {
					return false
				}
				op4, err := scan.Byte()
				if err != nil {
					return false
				}
				if op4 == 0x28 {
					if f.mvpEmitMLConv3x3(r) {
						return true
					}
					return f.mvpEmitMaxPool2x2(r)
				}
				if op4 == 0x41 {
					v4, err := scan.I32()
					if err != nil {
						return false
					}
					switch v4 {
					case 4:
						return f.mvpEmitMLIntDot(r)
					case 64:
						return f.mvpEmitSHA256Schedule(r)
					case 36:
						return f.mvpEmitVideoMotionSAD(r)
					default:
						if v4 >= 65536 {
							if f.mvpEmitWaveStencil(r) {
								return true
							}
							return f.mvpEmitJacobi2D(r)
						}
					}
				}
				return false
			}
		}
	}
	return false
}
