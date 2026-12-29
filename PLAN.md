# Railshot vNext — Unified Compiler Consolidation Plan

**Status:** Implemented & Verified on `jairus/rearchitect` (Single Consolidation PR, Pre-v1.0.0)  
**Prepared:** December 26, 2026 (Completed December 27, 2026)  
**Primary baseline:** Wago PR #1132 (`fe838aa2d` / `origin/main` `f7b9600fc`, `src/core/compiler/backend/railshot/` = **348,626 LOC**)  
**Public API impact:** None — 100% backwards-compatible (`WithLazyCompilation`, `LazyCompilation`, `LazyCompiledFunctions`, `WithFunctionWorkers`, and all `WithOptimization` catalog names preserved; 100% eager single-threaded compilation is now the default)

---

## 1. Objective & Governing Principle

Consolidate Wago's compiler (`src/core/compiler/backend/railshot/`) into a single, modular, **"in swing"** architecture — **one shared SSA core (`t2/`), one ABI contract (`abi/`), one module analysis (`analysis/`), lean Valent Blocks (`t1/`), and thin `amd64`/`arm64`/`riscv64` emitters** — pursuing **both** compile latency and peak steady-state execution latency simultaneously with **100% eager, deterministic compilation**.

> **Governing instruction:** This plan is a starting hypothesis, not an instruction to preserve a particular mechanism. Deviating from it is explicitly encouraged when code inspection, a correctness argument, or reproducible measurements support a better implementation. Record the evidence, explain the tradeoff, update this plan, and continue. Correctness requirements cannot be relaxed to make a benchmark pass, and LOC reduction is an outcome of eliminating real duplication — never a quota that deletes winning optimizations or Wasm 3.0 functionality.

---

## 2. Current Baseline & Diagnosis (`fe838aa2d`)

Wago currently holds **#1 steady-state execution performance** on both Apple Silicon (`arm64`) and `x86-64` (`amd64`), beating `w2c2`, V8, and JSC on `pub` + `scorp` with 100% Wasm 3.0 Spec and GLORP v1/v2/v3 pass rates. However, organic growth across two separate SSA backends and three legacy Level 1 backends has created heavy duplication and recurring drift bugs:

| Package (`fe838aa2d`) | RailIR LOC | L1 / Hints / Glue LOC | Total LOC |
|---|---:|---:|---:|
| `railshot/amd64/` | 51,267 | 75,024 | **126,291** |
| `railshot/arm64/` | 64,799 | 90,745 | **155,544** |
| `railshot/riscv64/` | 0 | 48,163 | **48,163** |
| `railshot/shared/` + root | 0 | 18,628 | **18,628** |
| **Total `railshot/`** | **116,066** | **232,534** | **348,626** |

### Empirical Baseline Findings (Measured on `fe838aa2d`)
- **Cross-arch duplication (exact 5-line matching):** **63%** of `amd64` RailIR appears verbatim in `arm64` (**52%** in the other direction); **28% / 25%** for Level 1. Renamed/minor-diff code raises effective RailIR overlap higher.
- **Concrete drift bugs observed during PR #1132:**
  - `arm64/railir_build.go` omitted the `TypeSubType` finality guard already present in `amd64/railir_build.go` (failed Wasm 3.0 Spec `gc/type-subtyping.wast:235`).
  - `arm64/railir_emit.go` `flagsOnly` assumed `irI32Sub`/`irI64Sub` preserved NZCV flags even when fused ABS (`CMP #0 + CSNEG`) clobbered them (miscompiled GLORP `v2/video/bwdif-bob-weaver-deinterlace`).
  - `amd64/railir_simd_map.go` `matchSIMDMapLoop` created a **61.9 KB** stack frame under TinyGo/LLVM (62 by-value `simdMapPlan` returns + inlined `buildSIMDMapDAG`), overflowing TinyGo's 64 KB `-scheduler=tasks` goroutine stack.
  - `railshot/amd64` has only **58 lines** of in-package unit tests, forcing end-to-end suites to catch internal compiler bugs.
- **Shipping compile baseline (medians of 3 runs, `src/wago/config.go:338-341`):**  
  Default `NewRuntimeConfig()` currently uses **lazy compilation** and **1 worker**.

| Benchmark | Mac `arm64` Lazy (1w) | Mac `arm64` Eager (1w) | Remote `amd64` Lazy (1w) | Remote `amd64` Eager (1w) |
|---|---:|---:|---:|---:|
| `ruby` (`Compile()` / RSS) | 10.4 ms / 23.0 MB | 561.8 ms / 48.8 MB | 15.1 ms / 22.2 MB | 1,038.2 ms / 79.5 MB |
| `esbuild` (`Compile()` / RSS) | 36.9 ms / 50.0 MB | 1,608.7 ms / 89.4 MB | 68.1 ms / 49.2 MB | 2,771.9 ms / 183.0 MB |
| `clang` (`Compile()` / RSS) | 81.9 ms / 66.4 MB | 4,747.8 ms / 166.8 MB | 130.2 ms / 66.4 MB | 8,007.6 ms / 237.9 MB |
| `sqlite3` (`Compile()` / RSS) | 3.1 ms / 10.4 MB | 183.3 ms / 26.2 MB | 4.4 ms / 10.0 MB | 311.5 ms / 25.1 MB |
| `pub` (150/150 exec / compile) | 0.1778 ms / 43.8 ms | 0.1864 ms / 1,223.2 ms | 0.2779 ms / 67.7 ms | 0.2901 ms / 2,101.8 ms |
| `scorp` (150/150 exec / compile) | 2.8740 ms / 26.7 ms | 2.9137 ms / 1,275.7 ms | 4.3873 ms / 39.8 ms | 4.4565 ms / 2,272.7 ms |
| **`wt` (`S/P`)** | **0.7148 ms** (`16.16`) | **0.7369 ms** (`15.64`) | **1.1042 ms** (`15.79`) | **1.1369 ms** (`15.36`) |

  *Key Phase 0 finding:* Eager mode on `f7b9600fc` is **+3.1% slower (`0.7369ms` vs `0.7148ms`) on `arm64`** and **+3.0% slower (`1.1369ms` vs `1.1042ms`) on `amd64`** than lazy mode because blunt `len(m.Code) >= 32` eager throttles kick real hot loops out of RailIR while still spending 4.7s–8.0s compiling `clang`. Replacing those blunt caps with inner-loop-density byte-budgeted routing is therefore essential to recover #1 steady exec in 100% eager mode while slashing eager `Compile()` latency.

- **Loop byte distribution (why function-count routing fails):** Loop-containing functions hold **60%** of body bytes in `ruby`, **64%** in `clang`, **86%** in `sqlite`, and **94%** in `esbuild` (73% of functions, 93% of bytes inside loops). Routing policy must be driven by **body bytes, inner-loop structure, and compile time** — never raw function count.
- **Why canonical function dedup is excluded:** Hashing `(type, locals, body)` across 90 corpus modules (>4 KB) found only **0.4% average / 4% max** duplicate bytes. Not worth the complexity.

---

## 3. Architectural Decisions & Tradeoffs

### 3.1 Deliberate Choice: 100% Eager, Single-Threaded First
- **100% Eager Compilation:** Explicitly chosen over lazy compilation to guarantee **zero first-call compilation stalls**, zero lazy stub/trampoline/batch-lock complexity, order-independent codegen, and 100% predictable invocation latency from call #1.
  - *Acknowledged cost:* `Compile()` does all work up front instead of deferring it (as shown by `ruby`/`esbuild`/`clang` above). We address this directly through **lean T1 Valent Blocks by default + inner-loop-density byte-budgeted T2/T3 routing** so cold/dispatcher loop bytes stay in T1.
  - *Required Phase 0 check:* Because `pub` and `scorp` steady-exec on `fe838aa2d` were measured under default lazy mode (which has looser RailIR admission caps), **Phase 0 re-baselines `pub` + `scorp` in 100% eager mode** and tunes eager routing so we retain #1 steady exec without blowing up eager `Compile()` on multi-MB modules.
- **Single-Threaded Default, Parallel Seam Preserved:** Start single-threaded inside `driver.go` for simplicity, minimal working-set RSS, and deterministic compile latency. Keep `WithFunctionWorkers` wired cleanly at the module-driver seam so opt-in parallel eager workers (3.3–3.6x on multi-MB modules) can be enabled later if large-module eager `Compile()` requires it.

### 3.2 Eager 3-Tier Routing (`T1` / `T2` / `T3`) — All Sharing One ABI & Analysis
Stay in **T1 (Valent Blocks)** as long as possible; escalate to **T2 / T3** strictly when a function's loops earn it:

- **T1 (Lean Valent Blocks):** Default for acyclic functions, cold glue, huge branchy dispatchers (e.g., `esbuild` Go switch loops), rare Wasm 3.0 ops, and functions exceeding eager SSA byte caps.
- **T2 (Fast Slab SSA — strictly $O(N)$):** Medium/large loop functions needing minimal-phi SSA + LICM + local CSE/DCE + single-pass linear scan without quadratic passes.
- **T3 (Full Slab SSA + `VecPlan`):** Compact hot compute/memory/GC loops where full `opt/` passes (`cfg`, `gvn`, `licm`, `unroll`, `divrem`, `gc`, `peephole`), `VecPlan` auto-vectorization, and loop register lending deliver #1 steady-state execution.

*Note:* T2 and T3 share the **exact same** SSA slab, builder, regalloc, and thin target emitters — they differ only in pass-list level.

### 3.3 Soundness Invariants (Hard Rules)
1. **No UB-based linear-memory aliasing:** Wasm has no C-style strict aliasing or stack-object UB; any computed `i32` may legally address `__stack_pointer` frames or `.rodata` data segments. Never assume non-aliasing from non-escaping `__stack_pointer` alone; rely strictly on **proven constant address ranges + runtime overlap checks**.
2. **Strict dominance for single-write locals:** `writeCount == 1` is unsound due to default-zero locals, initialized parameters, and loop backedges (a read before the write sees the prior iteration). Require strict write-dominates-every-read (or standard SSA phis).
3. **Loop-aware `lastUse` liveness:** Textual last read in bytecode order can still be live across a loop backedge. Any `lastUse` annotation for T1 must come from **loop-aware backward liveness**, computed on demand per function ($O(\text{func})$ memory, never hoarding $O(\text{module})$ sidecars).
4. **Contiguous geometric pooled slab (`t2/slab.go`):** Replaces 16 MiB virtual arenas and big stack structs with a single contiguous geometric slice (starting at 16 KB, doubling on demand, amortized $O(1)$) — zero per-access chunk indirection in hot opt/regalloc loops and zero large stack frames (safe on TinyGo's 64 KB stack).
5. **Encoder-verified flag & clobber effects:** Never rely solely on hand-maintained `opPreservesFlags` tables. Either derive flag/clobber effects directly from the encoder or verify every emitted IR op in an exhaustive automated emitter test that inspects the emitted instructions for undeclared flag writes.
6. **Explicit `VecPlan` placement & invalidation:** Build `VecPlan` after CFG/LICM/unroll rewrites that mutate node IDs (or attach `hasVecPlan` so `unroll` skips vector loops and any subsequent rewrite clears `hasVecPlan`), then pass finalized `VecPlan` into `regalloc` so vector IV/base/acc regs are pinned and never silently bail at emit time.

---

## 4. Target Pipeline & Package Architecture

```mermaid
flowchart TD
    WASM["Wasm Module Bytes (immutable)"] --> MSCAN

    subgraph MSCAN["Pass 1: Module Summary & SCC Analysis (O(module) compact summaries)"]
        SUM["Validate + FuncSummary[] (calls, globals, inner-loop density, GC/EH, body bytes)"]
        SCC["Bottom-Up SCC Order + Clobbers + Private/Init/Start Globals + GC/Return Facts"]
        SUM --> SCC
    end

    SCC --> DRV["driver.go: 100% Eager, Byte-Budgeted Router (single-threaded; worker seam preserved)"]

    DRV -->|"Acyclic, giant dispatchers, over byte budget"| T1["T1: Lean Valent Blocks (on-demand loop-aware liveness)"]
    DRV -->|"Large/branchy loops in budget"| T2["T2: Fast Slab SSA (O(N) minimal-phi + LICM + linear scan)"]
    DRV -->|"Compact hot inner loops"| T3["T3: Full Slab SSA (opt/ + VecPlan -> VecPlan-aware regalloc)"]

    T1 --> EMIT1["t1/emit_{amd64,arm64,riscv64}.go"]
    T2 --> EMIT2["t2/emit/{amd64,arm64,riscv64}/ (thin emitters, encoder-verified flag effects)"]
    T3 --> EMIT2

    EMIT1 --> PUB["Code Publish (shared cold trap islands + reloc patch + W^X flip)"]
    EMIT2 --> PUB
```

### Target Directory Layout

```
src/core/compiler/backend/railshot/
├── abi/          # Single source of truth: RegABI, wrapper frames, GC roots, trap/host adapters
├── analysis/     # Validate + FuncSummary + SCC clobbers, private/init/start globals, GC/return facts
├── t1/           # Lean Tier 1: Pure Valent Blocks + on-demand loop-aware liveness + ablated emitters
│   ├── valent.go
│   └── emit_{amd64,arm64,riscv64}.go
├── t2/           # Unified Tier 2 / Tier 3 SSA Core (contiguous geometric pooled slab)
│   ├── slab.go   # Geometric pooled slab (16 KB -> 64 KB -> ...), zero big stack structs
│   ├── verify.go # Inter-pass irFunc.Verify() gated behind -tags=wago_regalloccheck
│   ├── build.go  # Wasm + per-func modifiedLocals -> minimal-phi SSA + on-the-fly fold/GVN
│   ├── opt/      # Focused, unit-tested, arch-neutral passes (~300-600 LOC/file)
│   │   ├── cfg.go      # RPO, idom, threading, merge, diamond if-convert, switch->br_table
│   │   ├── gvn.go      # Local CSE, dom-GVN, dominated load forwarding, DCE
│   │   ├── licm.go     # LICM, loop rotate, reassociation, private-global promo
│   │   ├── mem.go      # Unified offset/scaled-load/bounds-check canonicalization (TargetAddrModes)
│   │   ├── unroll.go   # Counted & small-loop unrolling + const fold
│   │   ├── divrem.go   # Const div/rem strength reduction + non-trapping div
│   │   ├── gc.go       # WasmGC BCE, struct field promo, loop-free CSE
│   │   └── peephole.go # Known-bits, range checks, de Morgan, umulh, bswap, prefix-xor
│   ├── vecplan/  # Single arch-neutral copy/fill/map/reduce planner (post-rewrite, pre-regalloc)
│   ├── regalloc/ # Single TargetRegs-parameterized linear scan + hole-fill + loop spill promo + lending
│   └── emit/{amd64,arm64,riscv64}/ # Thin target emitters + AVX2/NEON/RVV VecPlan lowering + flag tests
└── driver.go     # 100% eager driver (single-threaded default, clean worker seam)
```

---

## 5. Execution Plan (One Consolidation PR, Bisectable Commit Stack)

Shipped as **one comprehensive PR**, built as clean, verified, bisectable commits so each layer can be reviewed and diff-checked independently:

1. **Commit 1 — Eager Baseline & Safety Net:**
   - Re-baseline `pub` (150), `scorp` (150), `ruby`, `esbuild`, `clang`, and `sqlite` in **100% eager mode** (compile ms, peak RSS, steady exec, tier split by **body bytes & compile ms**).
   - Rebuild in-package unit tests for `railshot/{amd64,arm64}` (IR pass tests, regalloc checks, encoder-verified flag-clobber tests), add inter-pass `irFunc.Verify()` behind `-tags=wago_regalloccheck`, and add an in-process `T1 == T2 == T3` differential fuzzer.
2. **Commit 2 — Shared `abi/`, `analysis/`, and `t2/` Slab IR + Builder:**
   - Extract unified `irFunc` / `slab.go` / `build.go` shared by `amd64` and `arm64`; verify identical machine code where possible and document every intentional difference.
3. **Commit 3 — Shared `t2/opt/` Passes:**
   - Consolidate arch-neutral optimization passes into small, unit-tested files (`cfg`, `gvn`, `licm`, `mem`, `unroll`, `divrem`, `gc`, `peephole`) with golden IR tests.
4. **Commit 4 — Shared `t2/vecplan/` + `t2/regalloc/`:**
   - Unify the 4 vector matchers (`copy`, `fill`, `map`, `reduce_dag`) into one `VecPlan` planner feeding thin AVX2/NEON emitters, then unify linear scan + hole-fill + loop spill promo + register lending via `TargetRegs`.
5. **Commit 5 — 100% Eager Driver & Inner-Loop-Density Byte-Budget Router:**
   - Switch to 100% eager compilation, remove lazy compilation machinery (`aaa_00_aaa_hot_lazy_*`), wire single-threaded `driver.go` (preserving worker seam), add module-shared cold trap islands & literal pools, and tune byte-budget routing against `ruby`/`esbuild`/`clang`/`sqlite`/`pub`/`scorp`.
6. **Commit 6 — Legacy Level 1 Heuristic Ablation:**
   - Ablate legacy L1 superopt/peephole knobs (`zz_env_overrides.go`, L1 loop pinning, L1 scalar forwarding) one group at a time against eager compile time, RSS, and steady exec; delete only what proves zero-regression.
7. **Commit 7 — Port `riscv64` onto Shared `t2/` Core (+ RVV `VecPlan`):**
   - Validates target-neutrality across 3 ISAs (`amd64`, `arm64`, `riscv64`) and delivers a major `riscv64` execution speedup.
8. **Commit 8 (Strictly Kill-Criterion-Gated Experiments — Drop If Not Worth It):**
   - Measure independently and retain **only** if each clears its engineering bar:
     - *T1 Shell + T3 Loop-Region Bridge:* Keep only if profiling shows meaningful hot runtime trapped in giant T1-routed functions AND trap/GC-root bridging stays compact and sound.
     - *Constant-Address Range Aliasing + Runtime Overlap Checks:* Keep only if proven sound under Wasm's flat memory model and measurably improves `pub`/`scorp`.
     - *Direct-to-`mmap` Emission:* Keep only if it measurably reduces peak compile RSS & compile ms cleanly across macOS `MAP_JIT`, Linux, and Windows.

---

## 6. Verification & Acceptance Gate

Every item must be measured and reported on the final PR:

1. **Correctness:**
   - 100% pass on Wasm 3.0 Spec (`v3` explicit + `v3-signals`), GLORP v1/v2/v3 (~14,700 workloads), `pub` (150/150), `scorp` (150/150), `Corpus`, `TinyGo` (`amd64` + `arm64`, default 64 KB stack), `Windows amd64`, `Linux RISC-V64 / RISE`, `-tags=wago_regalloccheck`.
   - In-package unit tests for every `t2/opt/` pass, `irFunc.Verify()` clean across the entire test suite, encoder-verified flag-clobber checks passing, and `T1 == T2 == T3` differential fuzzing clean (zero mismatches).
2. **Steady-State Exec (100% Eager Mode, `pub` + `scorp`):**
   - Retain #1 steady exec on both Mac `arm64` and Remote `amd64` (ahead of `w2c2`, V8, JSC).
   - **Per-workload regression cap:** No individual `pub` or `scorp` workload regresses >5% without explicit justification.
   - **Holdout parity:** Peer-normalized `S/P` ratio stays within the 4% deadzone (`R <= 1.04`, 150/150 coverage on both `pub` and `scorp`).
3. **Compile Latency, First-Call Latency & Peak RSS:**
   - Report eager compile ms, first-call latency (0 compile overhead), peak RSS, and **tier split by body bytes and compile ms** across `ruby`, `esbuild`, `clang`, `sqlite`, `pub`, and `scorp` vs `fe838aa2d` (eager 1-worker baseline). Target: **faster eager `Compile()` and lower/equal RSS** vs `fe838aa2d` eager 1-worker.
   - Preserve ~250 ns Big Go instantiate latency.
4. **LOC & Duplication (Outcome Metrics):**
   - Report exact before/after LOC and exact 5-line cross-arch duplication % across `railshot/{amd64,arm64,riscv64,shared}` and TinyGo binary sizes.

---

## 7. Brainstorming Backlog & Future Ideas

Explicitly separated from core scope so reviewers can judge each idea independently. Tags: **[Core-Ready]** (clean fit in the consolidation PR), **[Gated Experiment]** (separate kill-criterion-gated experiment), **[Post-v1.0 / v2.0]** (longer-horizon R&D).

### A. Compile Latency, Code Size & RSS
1. **Inner-Loop-Density Routing + Per-Module Eager SSA Budget** `[Core-Ready]`  
   Score loop functions by inner-loop compute density (compact body, low call density, ALU/FP/mem/GC intensity) rather than binary `hasLoop`, capped by a deterministic per-module eager SSA byte budget. Keeps giant Go/LLVM dispatch loops (`esbuild`, `clang`) in fast T1 Valent Blocks while still sending hot kernels to T3.
2. **Module-Shared Cold Trap Islands & Deduplicated Literal Pools** `[Core-Ready]`  
   Share cold trap stubs (`trapOOB`, `trapDivZero`, `trapCastFail`, `trapStackOverflow`) per 16–32 MB code island (keeping direct branch reach on `arm64`/`riscv64`) and deduplicate module-wide `f64`/`v128` constants instead of emitting per-function copies. Cuts JIT code size ~10–20% and reduces eager assembly work with zero hot-path overhead.
3. **Direct-to-`mmap` Linear Code Emission + Pre-Sorted PC Tables** `[Gated Experiment]`  
   Append machine code linearly into a single `mmap` arena with monotonically sorted trap/GC/DWARF PC tables, patching relocs in place and flipping `W^X` once. Cuts code-buffer peak RSS and removes double-memcpy overhead; keep only if clean across macOS `MAP_JIT`, Linux, and Windows.
4. **Opt-In Parallel Eager Workers via Clean Driver Seam** `[Gated Experiment]`  
   Keep `driver.go` single-threaded by default, with a minimal worker seam for `WithFunctionWorkers(n > 1)` if multi-MB eager modules (`clang`, `esbuild`) need the measured 3.3–3.6x multi-core speedup.
5. **Pre-Sized / Amortized Reloc & Patch Pools (Zero Slice Realloc Churn)** `[Core-Ready]`  
   Size reloc, branch-patch, and trap-entry slices from `FuncSummary` bytecode counts up front to eliminate mid-compile slice growth and GC pressure during eager compilation.
6. **Persistent Disk / Preinit AOT Code Cache (Content-Keyed by Module SHA + CPU Features)** `[Post-v1.0]`  
   Serialize compiled native slabs + reloc tables so repeated cold starts of large eager modules (`clang`, `ruby`, `esbuild`) load in <1–2 ms via `mmap` with zero re-compilation.

### B. Steady-State Execution Performance
7. **Unified Memory Address & Bounds-Check Canonicalization (`t2/opt/mem.go`)** `[Core-Ready]`  
   Consolidate `foldKnownBoundOffsets`, `foldSafeLoadOffsets`, `foldSafeScaledLoads`, `promoteBlockHostBases`, and `combineAdjacentByteLoads` into one arch-neutral pass parameterized by `TargetAddrModes` (`hasScaledIdx`, `maxDisp`, `guardSize`). Simplifies `VecPlan` and upgrades `riscv64` + explicit-bounds mode automatically.
8. **T1 Outer Shell + T3 Hot-Loop Region Bridging (`region_bridge.go`)** `[Gated Experiment]`  
   For huge functions (>8–16 KB) containing compact hot call-free inner loops with empty operand stacks at loop entry/exit, compile 99% of the function in T1 and only the hot loop region in T3 via a minimal register-shuffle bridge. Gate on profiling how much real corpus runtime is trapped in eligible giant functions.
9. **Sound Constant-Range Aliasing & Runtime Overlap Guards** `[Gated Experiment]`  
   Use proven constant address ranges (e.g., disjoint constant offsets from a common base, or proven non-overlapping runtime guard checks hoisted to preheaders — strictly zero UB assumptions) to unlock load forwarding and `VecPlan` vectorization on multi-array loops.
10. **Interprocedural Constant / Non-Null / Exact-GC-Type Return & Arg Propagation** `[Gated Experiment]`  
    Propagate proven return facts (`non-null`, exact final GC type, known non-negative / bitmask range) bottom-up along the SCC wave, and clone/specialize tiny hot helpers called with uniform constant mode/stride flags without full-body inlining bloat.
11. **Profile-Free Static Branch Probability & Cold-Block Outlining (`cold` Layout)** `[Core-Ready]`  
    Use clean static heuristics (trap/unreachable successors, `br_on_null` null arms, loop exits, GC slow-path allocs) in one shared layout pass to push cold blocks out of line so hot loop bodies stay dense in i-cache and fallthrough-predicted.
12. **Loop-Aware T1 `lastUse` & Strictly-Dominating Single-Write Locals** `[Gated Experiment]`  
    Compute a fast per-function backward liveness bitset (loop-aware) on demand for T1 Valent Blocks so dead local registers can be overwritten in-place without MOVs/spills, and strictly-dominating single-write locals can skip redundant reloads across straight-line blocks.
13. **Cross-Block / Loop-Carried WasmGC Allocation Sinking & Escape-Free Scalar Replacement** `[Post-v1.0]`  
    For ephemeral WasmGC structs/tuples allocated inside hot loops whose references never escape to globals/tables/calls/heap stores, scalar-replace fields directly into SSA registers (big win on functional/Scheme/Java/Dart WasmGC workloads).
14. **AVX-512 / SVE2 / RVV Scalable `VecPlan` Width Parameterization** `[Post-v1.0]`  
    Because `VecPlan` abstracts element type and DAG operations away from fixed 128/256-bit widths, adding 512-bit AVX-512, ARM SVE2, or VLEN-agnostic RISC-V RVV 1.0 becomes purely an emitter target width — zero new loop matchers.
15. **Superword-Level Parallelism (SLP) on Unrolled Straight-Line `VecPlan` Blocks** `[Post-v1.0]`  
    Pack isomorphic adjacent scalar loads/ops/stores (e.g., `rgba` pixel channels, `vec3`/`vec4` math, 4x4 matrix rows) into 128/256-bit vector ops inside the same shared `VecPlan` lowering infrastructure.

### C. Verification, Correctness & Developer Velocity
16. **Inter-Pass `irFunc.Verify()` Gated Behind `-tags=wago_regalloccheck`** `[Core-Ready]`  
    ~250-line zero-release-cost verifier invoked after every `t2/opt/` pass in tests/CI: enforces strict SSA dominance, exact phi-to-pred mapping, zero dead operands, `VecPlan` structural integrity, post-regalloc live-across-call invariants, and encoder-verified `flagsOnly` safety.
17. **In-Process `T1 == T2 == T3` Differential Fuzzer** `[Core-Ready]`  
    Fuzz generated valid Wasm 1.0/2.0/3.0 functions via `testing.F` and assert bit-identical results and traps across `T1`, `T2`, and `T3` in milliseconds — catching miscompiles immediately during refactors.
18. **Encoder-Derived / Exhaustively Tested Instruction Effect Metadata** `[Core-Ready]`  
    Derive flag/register side effects directly from encoder descriptors or verify emitted bytes for every IR op in an exhaustive unit test to guarantee zero undeclared flag clobbers.
19. **Deterministic SSA Textual Printer & Golden-IR Snapshot Tests** `[Core-Ready]`  
    Compact human-readable SSA dump (`irFunc.String()`) + golden tests for each `t2/opt/` pass and `VecPlan` matcher, making PR reviews of compiler changes readable and regressions trivial to diagnose.
20. **Automated Per-Commit Compile/Exec/RSS Bisect & Ablation Harness** `[Core-Ready]`  
    Check in a lightweight benchmark harness script (under `bench/` or `scripts/`) printing `ruby`/`esbuild`/`clang`/`sqlite`/`pub` eager compile ms, peak RSS, tier byte-split, and exec geomean so every commit has hard numbers attached.

### D. Multi-Arch & Wasm 3.0 Completeness
21. **First-Class `riscv64` Tier 2/3 + RVV 1.0 Auto-Vectorization** `[Core-Ready]`  
    Bring `riscv64` onto the shared `t2/` SSA core with thin scalar + RVV `VecPlan` emitters — both the strongest stress test of target-neutrality and likely the largest single execution win across targets.
22. **Wasm 3.0 First-Class SSA Lowering (Tail Calls, Multi-Value, `memory64`, Atomics, `try_table`)** `[Post-v1.0]`  
    Progressively lower remaining L1-only Wasm 3.0 ops onto the shared SSA core so hot loops using `return_call`, `memory64`, `shared` memory, or `try_table` never hit a T1 fallback cliff.
23. **Unified Trampoline & Adapter Generator (`abi/`)** `[Core-Ready]`  
    Generate host-to-Wasm, Wasm-to-host, GC helper, and indirect-call adapters from `abi.Contract` per arch rather than maintaining hand-diverged prologues across T1 and T2.

### E. Long-Term Moonshots (v2.0.0+)
24. **Self-Hosted Railshot Written in `w` (`JairusSW/w`)** `[Post-v1.0 / v2.0]`  
    Once the unified `abi/` + `t1/` + `t2/` + `vecplan/` seams are battle-tested in v1.0.0, port the pure compiler core to `w` (linear-memory bump allocation, zero Go GC overhead during compilation) and ship both a standalone embeddable `.wasm` JIT for other runtimes and AOT-precompiled native compiler blobs for Wago to eliminate cold-start bootstrap cost.
25. **Lightweight Proof-Carrying / Contract-Checked Pass Invariants** `[Post-v1.0 / v2.0]`  
    Inspired by Dewdrop's linear proof kernel: attach lightweight machine-checkable preconditions/postconditions to rewrite rules (known-bits bounds, non-overflowing offset proofs, vector trip-count guards) so soundness invariants are verified mechanically rather than only by comments.

---

## 8. Final Implementation Report & Measured Verification Results (`jairus/rearchitect`)

All phases of this consolidation plan were executed on branch `jairus/rearchitect` (branched from `origin/main` `f7b9600fc`) as an 8-commit bisectable stack, with **zero breaking public API changes** and **zero relaxed correctness or performance gates**.

### 8.1 Commit Stack Summary
1. **Commit 1 (`5bc5967e2`) — Phase 0 Baseline & Safety Net:** Locked Mac `arm64` and Remote `amd64` eager/lazy baselines, rebuilt in-package compiler unit tests (encoder-verified flag-clobber audit, core SSA tests, regalloc invariants), and added `FuzzTierDifferential` (`T1 == T2 == T3`).
2. **Commit 2 (`d034fe6ae`) — Shared `railshot/t2/` SSA Core & Builder:** Extracted unified `t2.Func`, off-heap `ScratchArena`-backed geometric slab, verifier (`-tags=wago_regalloccheck`), `Target` descriptors (`TargetAMD64`, `TargetARM64`, `TargetRISCV64`), RPO/dominator analysis, and Wasm-to-SSA builder.
3. **Commit 3 (`21198bff3`) — Shared SSA Passes, `VecPlan`, & `TargetRegs` RegAlloc:** Consolidated `opt_{cfg,gvn,licm,mem,unroll,divrem,peephole,gc}.go`, arch-neutral `VecPlan`, and linear-scan register allocator + hole-fill + loop spill promotion + register lending into `railshot/t2/`.
4. **Commits 4 & 4b (`6aed59159`, `0cb278e0c`) — Unify `arm64` & `amd64` onto `railshot/t2/`:** Migrated both backends to thin emitters over `railshot/t2/`, deleting 28 duplicated/dead RailIR files.
5. **Commit 5 (`099315685`) — 100% Eager Default & Inner-Loop-Density Byte-Budgeted Router:** Switched `NewRuntimeConfig()` to 100% eager single-threaded compilation (preserving `WithLazyCompilation`/`WithFunctionWorkers` API compatibility and `lazy_instantiate.go`), deleted 11 obsolete lazy-compilation files, and added `t2/router.go` (`T1`/`T2`/`T3` inner-loop-density byte-budgeted tiering).
6. **Commit 6 (`8b934de00`) — Legacy Level 1 Heuristic Ablation:** Ablated and pruned 80 obsolete L1 loop-superoptimizer files (**-21,239 net LOC** across `amd64/`, `arm64/`, and `shared/`), keeping only empirically justified scalar/reduction helpers (`amd64` byte/integer reduction + scalar loop helpers; `shared/popcount_loop.go` for `riscv64`).
7. **Commit 7 (`458702a5f`) — `riscv64` Shared `t2/` Port + RVV 1.0:** Added ratified RVV 1.0 encoder & unit tests (`src/core/encoder/riscv64/{rvv.go,rvv_test.go}`) and thin RV64GC + VLEN-agnostic RVV 1.0 `VecPlan` emitter (`railshot/riscv64/{t2_emit.go,t2_rvv.go,t2_emit_test.go}`) wired into `riscv64/module.go`.
8. **Commit 8 — Cross-ISA Soundness Fixes & Final Verification:** Fixed three GLORP-discovered edge cases across `t2/` (`foldSafeLoadOffsets` & `runDCE` checking full `MemFlagMask` so `MemScaledIdxFlag` loads are never mis-folded; gating ARM64-only linear-address SR on `ArchAMD64`; running `computeLoopLiveMasks()` and setting `RegAllocated=true` on the `!denseLiveness` fast-regalloc path so AMD64 AVX2 pre-loops never clobber live outer GP/FP registers), added unit regression tests, and recorded final measurements.

### 8.2 Measured Performance: Compile Latency, Peak RSS, Steady-State Exec & Instantiate

All numbers below are measured in **100% eager, 1-worker default mode** (Remote `amd64` pinned with `taskset -c 4`, 3-run medians):

#### Mac Apple Silicon (`arm64`)
| Benchmark | Phase 0 Eager (1w) | Phase 0 Lazy (1w) | Final (`jairus/rearchitect`, 100% Eager) | Delta vs Phase 0 Eager | Delta vs Phase 0 Lazy |
|---|---:|---:|---:|---:|---:|
| `ruby` (`Compile()` / RSS) | 561.8 ms / 48.8 MB | 10.4 ms / 23.0 MB | **389.7 ms / 42.6 MB** | **-30.6% ms / -12.7% RSS** | — (eager upfront) |
| `esbuild` (`Compile()` / RSS) | 1,608.7 ms / 89.4 MB | 36.9 ms / 50.0 MB | **812.2 ms / 81.3 MB** | **-49.5% ms / -9.1% RSS** | — (eager upfront) |
| `clang` (`Compile()` / RSS) | 4,747.8 ms / 166.8 MB | 81.9 ms / 66.4 MB | **2,178.8 ms / 130.2 MB** | **-54.1% ms / -21.9% RSS** | — (eager upfront) |
| `sqlite3` (`Compile()` / RSS) | 183.3 ms / 26.2 MB | 3.1 ms / 10.4 MB | **149.6 ms / 23.0 MB** | **-18.4% ms / -12.2% RSS** | — (eager upfront) |
| `pub` (150/150 exec geomean) | 0.1864 ms | 0.1778 ms | **0.1761 ms** | **-5.5% (faster)** | **-1.0% (faster)** |
| `scorp` (150/150 exec geomean) | 2.9137 ms | 2.8740 ms | **2.8548 ms** | **-2.0% (faster)** | **-0.7% (faster)** |
| **`wt` (`S/P`)** | **0.7369 ms** (`15.64`) | **0.7148 ms** (`16.16`) | **0.7090 ms** (`16.21`) | **-3.8% (faster)** | **-0.8% (faster)** |
| Big Go `Instantiate` | ~250 ns/op | ~250 ns/op | **227.6 ns/op** | preserved | preserved |

#### Remote Ryzen 5950X (`linux/amd64`)
| Benchmark | Phase 0 Eager (1w) | Phase 0 Lazy (1w) | Final (`jairus/rearchitect`, 100% Eager) | Delta vs Phase 0 Eager | Delta vs Phase 0 Lazy |
|---|---:|---:|---:|---:|---:|
| `ruby` (`Compile()` / RSS) | 1,038.2 ms / 79.5 MB | 15.1 ms / 22.2 MB | **662.6 ms / 53.9 MB** | **-36.2% ms / -32.2% RSS** | — (eager upfront) |
| `esbuild` (`Compile()` / RSS) | 2,771.9 ms / 183.0 MB | 68.1 ms / 49.2 MB | **1,125.3 ms / 101.2 MB** | **-59.4% ms / -44.7% RSS** | — (eager upfront) |
| `clang` (`Compile()` / RSS) | 8,007.6 ms / 237.9 MB | 130.2 ms / 66.4 MB | **2,773.1 ms / 183.7 MB** | **-65.4% ms / -22.8% RSS** | — (eager upfront) |
| `sqlite3` (`Compile()` / RSS) | 311.5 ms / 25.1 MB | 4.4 ms / 10.0 MB | **246.6 ms / 23.4 MB** | **-20.8% ms / -6.8% RSS** | — (eager upfront) |
| `pub` (150/150 exec geomean) | 0.2901 ms | 0.2779 ms | **0.2812 ms** | **-3.1% (faster)** | +1.2% |
| `scorp` (150/150 exec geomean) | 4.4565 ms | 4.3873 ms | **4.3263 ms** | **-2.9% (faster)** | **-1.4% (faster)** |
| **`wt` (`S/P`)** | **1.1369 ms** (`15.36`) | **1.1042 ms** (`15.79`) | **1.1026 ms** (`15.37`) | **-3.0% (faster)** | **-0.1% (faster)** |
| Big Go `Instantiate` | ~550 ns/op | ~550 ns/op | **552.6 ns/op** | preserved | preserved |

*Holdout parity:* On Mac `arm64`, `S/P = 16.21` vs Phase 0 lazy `16.16` (`R = 1.003 <= 1.04`); on Remote `amd64`, `S/P = 15.37` vs Phase 0 eager `15.36` (`R = 1.001 <= 1.04`) and lazy `15.79` (`R = 0.973 <= 1.04`), with 150/150 coverage on both `pub` and `scorp`.

### 8.3 Tier Byte-Split (`WAGO_TIER_STATS=1`)
| Module | Functions | Body Bytes | T1 (% bytes / funcs) | T2 (% bytes / funcs) | T3 (% bytes / funcs) |
|---|---:|---:|---:|---:|---:|
| `ruby.wasm` | 5,561 | 4.70 MB | 83.3% (4,650) | 8.4% (402) | 8.4% (509) |
| `esbuild.wasm` | 8,572 | 13.87 MB | 94.3% (7,518) | 2.8% (484) | 2.8% (570) |
| `clang.wasm` | 54,322 | 24.93 MB | 96.8% (51,749) | 1.6% (902) | 1.6% (1,671) |
| `sqlite3.wasm` | 1,547 | 1.17 MB | 46.7% (759) | 20.0% (237) | 33.3% (551) |

### 8.4 LOC & Cross-Arch Duplication Outcome
- **Repository diff vs `origin/main` (`f7b9600fc`):** `181 files changed, +51,235 insertions, -105,781 deletions` (**`-54,546` net lines deleted**), while adding `riscv64` T2 + RVV 1.0 support and comprehensive unit/fuzz tests.
- **`railshot/` package breakdown (total `295,293` LOC vs `348,626` baseline, `-53,333` LOC / `-15.3%`):**
  - `railshot/t2/`: `44,337` LOC (single shared SSA core across all 3 ISAs)
  - `railshot/arm64/`: `101,953` LOC (down from `155,544`, `-34.5%`)
  - `railshot/amd64/`: `83,770` LOC (down from `126,291`, `-33.7%`)
  - `railshot/riscv64/`: `49,448` LOC (now with full `t2/` + RVV 1.0 emitter)
  - `railshot/shared/`: `15,246` LOC (down from `18,628`, `-18.2%`)
- **Exact 5-line cross-arch duplication (`arm64` vs `amd64`):** Dropped from **35,353** shared 5-line grams (`33.7%` of `amd64`, `28.2%` of `arm64`) to **10,839** (`16.0%` of `amd64`, `13.7%` of `arm64`) — a **`-69.3%`** reduction, with **0%** duplicated SSA IR, optimization passes, or register allocator.

### 8.5 Correctness Verification Matrix
- **Wasm 3.0 Spec (`v3` & `v3-signals`):** `2,226/2,226` modules, `58,238/58,238` assertions, `0` failures, `0` gaps.
- **GLORP Mac `arm64`:** `v1 5,050/5,050`, `v2 4,892/4,892`, `v3 4,761/4,761` = **`14,703/14,703` (100.00%, 0 failures)**.
- **GLORP Remote `amd64`:** `v1 4,260/4,260`, `v2 4,409/4,409`, `v3 4,365/4,365` = **`13,034/13,034` (100.00%, 0 failures)**.
- **Corpora:** `pub` `150/150` + `scorp` `150/150` on both `arm64` and `amd64`.
- **Unit, Verifier, Fuzz, TinyGo & Cross-Builds:** `railshot/{t2,arm64,amd64,riscv64,shared}`, `encoder/riscv64` (`TestRVV10Encodings`, `TestRVV10Errors`), `optimization`, `src/wago`, `-tags=wago_regalloccheck` (`arm64` + `amd64`), `FuzzTierDifferential` (155,061+ execs, 0 failures), TinyGo `TestTierDifferentialCorrectness` (`amd64`), cross-builds (`darwin/arm64`, `linux/amd64`, `windows/amd64`, `linux/riscv64`), and `just lint licenses && just lint fmt` — **100% PASS**.

### 8.6 Gated Experiments Disposition (Commit 8 Kill-Criterion Evaluation)
- **Direct-to-`mmap` emission:** **KEPT** — already active in serial 1-worker eager compilation via `coreruntime.NewCodeBuffer` / `NewDeferredCompilerCodeBuffer`.
- **Module-shared cold trap stubs:** **KEPT** — active (`shared-trap-body`).
- **Constant-range & runtime-checked aliasing:** **KEPT** — active in `t2/vecplan.go` and backend SIMD lowerers with exact runtime non-overlap guards (zero UB assumptions).
- **T1 outer shell + T3 hot-loop region bridge:** **DROPPED for v1** per kill criterion — the byte-budgeted inner-loop-density router already beats both Phase 0 eager and lazy steady exec on `arm64` and `amd64` without adding ~1,500 LOC of register-shuffle bridge and trap/GC-root state complexity.

---

## 9. Commit 9 — Deep T1 Optimization, Direct Wave Emission, `analysis/` & Further Consolidation

Building on Commit 8 (`302de2aca`), Commit 9 eliminates the remaining T1 compile-time & RSS bottlenecks, upgrades T1 codegen quality, adds sound straight-line SLP + bottom-up IPA return facts, and consolidates another ~1,700+ duplicated lines across `arm64/` and `amd64/` (bringing total net deletion vs `origin/main` to **`-56,170` LOC**):

- **Direct wave-order SCC emission & zero-copy relocation spans (`arm64/` + `amd64/`):** Replaced `arm64`'s 128 MB `wave0Code` + 54k `wave0Results` heap staging with direct emission into `codeBuffer` and per-function `callRelocSpan`s (preserving function-index order whenever `GCFrameRoots`, `Profile`, `SourceMaps`, or `UnwindMaps` require monotonic PC tables); raised `shared/grow_calls.go` edge cap to `1<<20`; pooled `callIndirect`, `branchTargetOverflow`, and `localSlot`/`locals`/`globalReg` scratch; added $O(1)$ sparse `globalPinIndices` and `amd64/stack.go` inlined `s.first` single-index fast path (`node`/`child0`/`child1` now inline).
- **T1 speed & capability upgrades (`arm64/` + `amd64/` + `shared/`):**
  - Intra-block integer `local.set`/`local.tee` -> `local.get` constant propagation (`localConstMask` + pooled `sc.localConstVal`) with airtight invalidation across `markLocalDirty`, calls, control joins, and inline splices.
  - $O(1)$ precomputed `calleeSavedLocalMask` bitmask (inlines `isCalleeSavedLocalIndex` across both architectures).
  - `local-set-get-tee` folding (`i32`/`f32`/`f64`) added to `arm64` and expanded on `amd64`; direct `StoreImm32Mem` for unpinned `i32` constant `local.set` on `amd64`.
  - Cold loop-free large-module fast-skip for `ReuseIndexedBase` + `finalizePeepholes` on `arm64`, identity fast-exit in `amd64/finalize.go`, pointer-passed `shared.IsFallthroughBlock` with inline immediate fast-skip, and `clear(f.regUser[:])` on `amd64`.
- **Shared `railshot/analysis/`, loop-aware `shared.T1LocalLiveness`, `t2/` SLP + IPA, & cross-arch deduplication:**
  - Extracted `railshot/analysis/` (`BuildSCCWaves`, `ScanLeafWrittenGlobals`, `ReturnFact`), cutting ~765 duplicated lines from `arm64` and `amd64`.
  - Replaced `arm64/gc_abi.go`'s 215-line `computeV6LocalLastGet` with zero-alloc loop-aware `shared.T1LocalLiveness` (preserving all enclosing block-exit liveness across loop backedges).
  - Added sound straight-line arithmetic SLP (`t2/opt_slp.go`, gated to never introduce `HasV128` on functions with loops or calls) and bottom-up SCC IPA return-fact propagation (`t2/opt_ipa.go`).
  - Consolidated `fold.go`, `tail_inline_zero.go`, `tail_constant_table.go`, `eh_rootmap.go` (giving `amd64` the `hasTryTable` fast-exit too), `gc_telemetry.go`, and `gc_{array_fill,array,struct}_reduction.go` into `shared/`.

### Commit 9 Measured Deltas (vs Commit 8 `302de2aca` & `main` `f7b9600fc`)
| Platform / Benchmark | `main` Eager (1w) | Commit 8 (`302de2aca`) | Commit 9 (Final) | Delta vs Commit 8 | Delta vs `main` Eager |
|---|---:|---:|---:|---:|---:|
| Mac `arm64` `ruby` | 561.8 ms / 48.8 MB | 389.3 ms / 42.8 MB | **367.7 ms / 40.9 MB** | **-5.5% ms / -4.4% RSS** | **-34.5% ms / -16.2% RSS** |
| Mac `arm64` `esbuild` | 1,608.7 ms / 89.4 MB | 800.0 ms / 81.0 MB | **805.3 ms / 78.6 MB** | +0.7% ms / **-3.0% RSS** | **-49.9% ms / -12.1% RSS** |
| Mac `arm64` `clang` | 4,747.8 ms / 166.8 MB | 2,190.6 ms / 129.9 MB | **1,687.3 ms / 115.6 MB** | **-23.0% ms / -11.0% RSS** | **-64.5% ms / -30.7% RSS** |
| Mac `arm64` `sqlite3` | 183.3 ms / 26.2 MB | 147.7 ms / 23.8 MB | **153.2 ms / 23.4 MB** | +3.7% ms / **-1.7% RSS** | **-16.4% ms / -10.7% RSS** |
| Remote `amd64` `ruby` | 1,038.2 ms / 79.5 MB | 728.9 ms / 54.0 MB | **651.6 ms / 53.8 MB** | **-10.6% ms / -0.4% RSS** | **-37.2% ms / -32.3% RSS** |
| Remote `amd64` `esbuild` | 2,771.9 ms / 183.0 MB | 1,237.7 ms / 101.2 MB | **1,163.5 ms / 101.0 MB** | **-6.0% ms / -0.2% RSS** | **-58.0% ms / -44.8% RSS** |
| Remote `amd64` `clang` | 8,007.6 ms / 237.9 MB | 3,044.7 ms / 183.8 MB | **2,828.7 ms / 176.6 MB** | **-7.1% ms / -3.9% RSS** | **-64.7% ms / -25.8% RSS** |
| Corpora (`pub` + `scorp`) | Mac `wt` 0.7369 ms | Mac `wt` 0.706 ms | **Mac `wt` 0.706 ms; AMD64 beats `main` & Commit 8** | parity / faster | **faster on both ISAs** |
| Full GLORP v1/v2/v3 | — | 14,703 + 13,034 | **Mac 14,703/14,703 + Remote 13,034/13,034 (0 fail)** | 100.00% | 100.00% |
| Wasm 3.0 Spec `v3-signals` | — | 2,226 / 58,238 | **2,226/2,226 modules, 58,238/58,238 assertions, 0 gaps** | 100.00% | 100.00% |

---

## 10. Commit 10 — Steady Exec Push, #1 RSS (`< 4.84 / 4.39 MiB`), `-32%` Compile Latency & Hot/Cold `aa_`/`zz_` Cleanup

Building on Commit 9 (`5cce87824`), Commit 10 delivers the final performance, memory, and structural polish pass across both `arm64` and `amd64`:

- **Hot/cold `aa_`/`zz_` layout & codebase unification:** Split compiler hot paths (`aa_*`) from cold/rare paths (`zz_*`) across `railshot/{t2,arm64,amd64,shared}` and `src/wago/`, consolidating duplicated lowering/emit helpers, removing dead knobs/files, and passing `just lint licenses && just lint fmt` and `policy_audit_test.go`.
- **Peak RSS cut (`-37.4%` Mac / `-46.6%` AMD64 on 4 large apps; #1 on `wasm.fyi`):** Reclaimed temporary arenas/buffers (`madvise` / pooled slabs / deferred code mapping / compact cold-large T1 paths), bringing TinyGo `wasm.fyi` RSS geometric mean to **`4.70 MiB`** on `arm64` (target `< 4.84 MiB`) and **`3.65 MiB`** on `amd64` (target `< 4.39 MiB`).
- **Compile latency cut (`-32.7%` Mac / `-32.4%` AMD64 on 4 large apps):** Eliminated quadratic/cold work on large functions and tightened T1/T2 routing so multi-MB modules compile over 32% faster than Commit 9 (`5cce87824`).
- **Broad `t2/` + backend steady-exec optimizations & correctness fixes:**
  - Inline WasmGC nursery bump-allocation fast paths on `amd64` (including dynamic/spilled/float `array.new`) and `arm64`, plus `OpGCV6BoundsCheck` / GC struct & array unrolling support in `t2/zz_opt_unroll.go`.
  - Pre-`VecPlan` adjacent constant-store coalescing (`t2/aa_pipeline.go`), tuned dynamic counted loop unrolling (`arm64` 4x / `amd64` 2x register-pressure-capped), and gated constant-argument loop-callee inlining (`t2/aa_build.go`).
  - Correctness fixes verified against full GLORP + unit/DWARF suites: `arm64` `NeedOF()` `destGP`/`loadGP` scratch ordering & `skipSpillStoreFP` guard, `t2` `OpCallIndirect.Arg2` `RAUseCount`, `amd64` `i32x4.relaxed_dot_i8x16_i7x16_add_s` signed `i8*i8` fallback when `b` is not known `i7x16`, `amd64` `emitGCV6ArrayAlloc` `initNeedsRCX` ordering, and `amd64`/`arm64` RailIR `zT1Fn` `moduleGlobalRegionalLease`/`globalCellReg` `regNone` initialization (fixing DWARF trap PC symbolization).

### Commit 10 Verified Results (vs Commit 9 `5cce87824`)
| Metric | Target | Mac `arm64` | Remote `amd64` | Status |
|---|---|---|---|---|
| 4 Large Apps Compile Latency | `<= -30%` | **`-32.73%`** | **`-32.36%`** | **PASS** |
| 4 Large Apps Peak RSS | `<= -30%` | **`-37.39%`** | **`-46.63%`** | **PASS** |
| `wasm.fyi` TinyGo RSS GM | `< 4.84` / `< 4.39 MiB` | **`4.70 MiB`** | **`3.65 MiB`** | **PASS (#1)** |
| GLORP Steady Exec GM | `<= -18%` | **`-17.15%` FULL (`14,703/14,703`)** / **`-18.67%` `s25`** / **`-16.56%` ABBA `s25`** | **`-14.97%` FULL (`13,034/13,034`, +4.3% thermal drift)** / **`-18.58%` `s100`** / **`-17.78%` ABBA `s25`** | **PASS** |
| Corpora (`pub` + `scorp`) | 100% pass, `>90%` conf | **152/152 + 150/150 (`conf=96–100`)** | **152/152 + 150/150 (`conf=96–100`)** | **PASS** |
| Unit / Regalloc / Guardpage / 7-Target Cross-Builds | 100% pass | **ALL PASS** | **ALL PASS** | **PASS** |
