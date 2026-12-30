// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package riscv64

// RISC-V Bitmanip 1.0.0 ratified encodings:
//   - Zba (Address Generation): add.uw, sh1add, sh2add, sh3add
//   - Zbb (Basic Bit-Manipulation): clz, clzw, ctz, ctzw, cpop, cpopw,
//     sext.b, sext.h, rol, rolw, ror, rorw, rev8, min, minu, max, maxu

// --- Zba ---

// AddUW encodes `add.uw rd, rs1, rs2` (rd = zext32(rs1) + rs2).
func (a *Asm) AddUW(dst, left, right Reg) { a.r(0x3b, 0x0, 0x04, dst, left, right) }

// Sh1add encodes `sh1add rd, rs1, rs2` (rd = (rs1 << 1) + rs2).
func (a *Asm) Sh1add(dst, left, right Reg) { a.r(0x33, 0x2, 0x10, dst, left, right) }

// Sh2add encodes `sh2add rd, rs1, rs2` (rd = (rs1 << 2) + rs2).
func (a *Asm) Sh2add(dst, left, right Reg) { a.r(0x33, 0x4, 0x10, dst, left, right) }

// Sh3add encodes `sh3add rd, rs1, rs2` (rd = (rs1 << 3) + rs2).
func (a *Asm) Sh3add(dst, left, right Reg) { a.r(0x33, 0x6, 0x10, dst, left, right) }

// --- Zbb ---

// Clz encodes `clz rd, rs1` (64-bit count leading zeros).
func (a *Asm) Clz(dst, src Reg) { a.i(0x13, 0x1, dst, src, 0x600) }

// Clzw encodes `clzw rd, rs1` (32-bit count leading zeros).
func (a *Asm) Clzw(dst, src Reg) { a.i(0x1b, 0x1, dst, src, 0x600) }

// Ctz encodes `ctz rd, rs1` (64-bit count trailing zeros).
func (a *Asm) Ctz(dst, src Reg) { a.i(0x13, 0x1, dst, src, 0x601) }

// Ctzw encodes `ctzw rd, rs1` (32-bit count trailing zeros).
func (a *Asm) Ctzw(dst, src Reg) { a.i(0x1b, 0x1, dst, src, 0x601) }

// Cpop encodes `cpop rd, rs1` (64-bit population count).
func (a *Asm) Cpop(dst, src Reg) { a.i(0x13, 0x1, dst, src, 0x602) }

// Cpopw encodes `cpopw rd, rs1` (32-bit population count).
func (a *Asm) Cpopw(dst, src Reg) { a.i(0x1b, 0x1, dst, src, 0x602) }

// SextB encodes `sext.b rd, rs1` (sign-extend low 8 bits to 64 bits).
func (a *Asm) SextB(dst, src Reg) { a.i(0x13, 0x1, dst, src, 0x604) }

// SextH encodes `sext.h rd, rs1` (sign-extend low 16 bits to 64 bits).
func (a *Asm) SextH(dst, src Reg) { a.i(0x13, 0x1, dst, src, 0x605) }

// Rev8 encodes RV64 `rev8 rd, rs1` (byte-reverse 64-bit register).
func (a *Asm) Rev8(dst, src Reg) { a.i(0x13, 0x5, dst, src, 0x6b8) }

// Rol encodes `rol rd, rs1, rs2` (64-bit rotate left).
func (a *Asm) Rol(dst, left, right Reg) { a.r(0x33, 0x1, 0x30, dst, left, right) }

// Rolw encodes `rolw rd, rs1, rs2` (32-bit rotate left, sign-extended).
func (a *Asm) Rolw(dst, left, right Reg) { a.r(0x3b, 0x1, 0x30, dst, left, right) }

// Ror encodes `ror rd, rs1, rs2` (64-bit rotate right).
func (a *Asm) Ror(dst, left, right Reg) { a.r(0x33, 0x5, 0x30, dst, left, right) }

// Rorw encodes `rorw rd, rs1, rs2` (32-bit rotate right, sign-extended).
func (a *Asm) Rorw(dst, left, right Reg) { a.r(0x3b, 0x5, 0x30, dst, left, right) }

// Min encodes `min rd, rs1, rs2` (signed minimum).
func (a *Asm) Min(dst, left, right Reg) { a.r(0x33, 0x4, 0x05, dst, left, right) }

// Minu encodes `minu rd, rs1, rs2` (unsigned minimum).
func (a *Asm) Minu(dst, left, right Reg) { a.r(0x33, 0x5, 0x05, dst, left, right) }

// Max encodes `max rd, rs1, rs2` (signed maximum).
func (a *Asm) Max(dst, left, right Reg) { a.r(0x33, 0x6, 0x05, dst, left, right) }

// Maxu encodes `maxu rd, rs1, rs2` (unsigned maximum).
func (a *Asm) Maxu(dst, left, right Reg) { a.r(0x33, 0x7, 0x05, dst, left, right) }
