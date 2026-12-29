// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package t2

// zRareFunc groups conditional/rare SSA passes (WasmGC, Mem64, DivRem,
// call-loop gap splitting, SLP vectorization, RISCV64 fusion) in a contiguous
// cold region at the end of the t2 package so MVP/Wasm1.0 modules avoid
// faulting in unused passes.
type zRareFunc struct{ *Func }
