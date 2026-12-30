# Changelog

Notable user-facing changes to Wago are recorded here. This changelog starts
with `v0.1.0-beta.8`; earlier prereleases remain available in the
[GitHub Releases](https://github.com/wago-org/wago/releases) history.

## [Unreleased]

## [v0.1.0-beta.20] - 2026-12-30

### Added

- Support signal-based guard-page bounds checks (`BoundsChecksSignalsBased`) for WebAssembly Threads and shared linear memories across Darwin, Linux, and Windows (`arm64` & `amd64`, Big Go & TinyGo), eliding software bounds checks on guarded 64 KiB shared memory 0.
  ([#1130](https://github.com/wago-org/wago/pull/1130))
- Add unified Railshot SSA core (`t2/`), 100% eager deterministic T1/T2/T3 tier routing, and RISC-V64 RVV auto-vectorization + `Zba`/`Zbb` bitmanip lowering.
  ([#1135](https://github.com/wago-org/wago/pull/1135), [#1138](https://github.com/wago-org/wago/pull/1138))

### Changed

- Major Railshot steady-state execution, compile latency, and RSS overhaul across ARM64, AMD64, and RISC-V 64:
  - Multi-versioned SLP auto-vectorization, closed-world IPO & RTA `call_ref` devirtualization, auto-TCO, interprocedural register partitioning, threaded `br_table` dispatch, SWAR byte-scan lowering, `.rodata` constant folding, shadow-stack promotion, inner-loop scheduling, loop micro-extraction, and GC barrier elision.
    ([#1132](https://github.com/wago-org/wago/pull/1132), [#1137](https://github.com/wago-org/wago/pull/1137), [#1138](https://github.com/wago-org/wago/pull/1138), [#1139](https://github.com/wago-org/wago/pull/1139))
  - Closed-table hot-loop inline PIC devirtualization for `call_indirect`, inline constant-size `memory.copy`/`memory.fill` in guarded memory, boolean `select`-to-bitwise & bit-range merging, guarded variable-stride IV bounds-check elimination, compact non-loop constant `div`/`rem` strength reduction, static `KnownMaxU64` Memory64 bounds-check elision, extended WasmGC/`div_u`/`rem_u` zero-extension elision, and improved router hotness propagation & TinyGo lean passes.
    ([#1141](https://github.com/wago-org/wago/pull/1141), [#1142](https://github.com/wago-org/wago/pull/1142), [#1143](https://github.com/wago-org/wago/pull/1143), [#1144](https://github.com/wago-org/wago/pull/1144), [#1145](https://github.com/wago-org/wago/pull/1145), [#1146](https://github.com/wago-org/wago/pull/1146), [#1147](https://github.com/wago-org/wago/pull/1147), [#1148](https://github.com/wago-org/wago/pull/1148))
- Speed up `f32`, `f64`, and 16-byte `v128` WasmGC array and struct field accesses on ARM64 with in-place operands, loop-hoisted index checks, and scaled inline fast paths.
  ([#1131](https://github.com/wago-org/wago/pull/1131), [#1133](https://github.com/wago-org/wago/pull/1133))
- Update APE standalone compilation and universal `wago-installer.com` packing from `gape` to `go-ape` (`v0.5.1`), defaulting to `cape` compression, adding `lzma` compression and native `windows/arm64` APE targets, and updating runtime cache lookup (`GOAPE_CACHE_DIR` / `~/.go-ape/bin`).
  ([#1136](https://github.com/wago-org/wago/pull/1136))

### Fixed

- Fix Railshot ARM64, AMD64, RISC-V 64, and shared compiler codegen, RailIR optimizer, and SIMD/NEON auto-vectorizer bugs (custom page sizes bounds checks, ARM64 `div_s`/`rem_s` by `-1` and negative powers of 2, `ALT_HOME` Tier C loop guard, `LICM` conditional-branch preheader hoisting, `foldDominatedBranches` float-compare negation, `threadConstBranchEdges` constants and dead predecessors, `promoteLoopGlobals` transitive remaps, `foldSafeLoadOffsets` scaled indices and barriers, `memarg.offset` 32-bit wraparound in auto-vectorizers, `elimLoopBoundsChecks` dominator-index lookup, baseline `spillFloor`/register-pressure/`localBase`/WasmGC/trap-order/tail-ABI bugs).
  ([#1134](https://github.com/wago-org/wago/pull/1134), [#1145](https://github.com/wago-org/wago/pull/1145))
- Fix machine-code encoder soundness bugs across ARM64, AMD64, and RISC-V 64 (`IndexedReuseAcceptsTarget` window ordering, `NeonFmulElemS` register range, `NeonHadd*` ADDP encoding, `PatchBranch14/19/26` validation, `FLdpOffset64` regalloc tracking, `pairImm7` and NEON shift/lane bounds, `StoreImmIdx` 8-byte sign extension, `BindRel32Tail`/`BindLocalRefTail` pointer alignment, and RV64 `Lhu`/`Sh`/`Fsw`/`Fsd` regalloc metadata).
- Fix WebAssembly 2.0/3.0 decoder, validator, frontend, IR, and optimization catalog bugs (Stack Switching `switch`/`on switch`/`CompCont` rec-groups & subtyping, Custom Descriptors `struct.new_desc`/`ref.cast_desc_eq`/`ref.get_desc`, exception result-bearing tags, `ValidatedFuncUsesSIMD` for `v128` globals/calls, `ApplyValidatedBodyEdits` feature/limit revalidation, frontend GC fast-path bypass & custom page size limits, `lowerGCValType` validation, polymorphic `br_table` & `bareBit` IR verification, and `Selection.Enabled` / `buildfeatures.Custom`).
- Fix `SLUICE`/`DREDGE` GC, core runtime, and `src/wago` lifecycle/concurrency bugs (multi-store SATB nursery recycling isolation, `ModeDredge` warm-pool/evacuation races and `ObjectType`/`*Typed`/checked-handle synchronization, `referenceLifetime.finalize` close race, `HostFuncRef` cross-module WasmGC type confusion, `Snapshot`/`Restore`/`Fork`/`Preinit`/`Codec` custom page sizes, `funcref` globals, passive elements/data, fuel bytecode instrumentation for WasmGC/EH/Stack Switching/Tag section ordering, Stack Switching `cont.bind`/`br`/`call_indirect`, sharded futex wait/notify wakeups, hardware dirty-page tracking on host writes and Linux RV64, DWARF/perf refcounting and symbolization, and `-tags=wagodebug`/`wago_profile`/`wago_no_guardpage`/`wago_standalone` build/runtime bugs).
- Fix CLI, plugin, registry, installer, standalone, bench, and script bugs (`promptYesNo` EOF-as-yes uninstall safety, `MultiSelect` nested bulk toggle/reject, `BoolSetting.Value` defaults, `wago compile --preinit` and APE AOT fallback cleanup, `wago init --plugin` URL validation, zsh completion `_files`/`$ZDOTDIR`, `/dev/null` TTY detection, Linux watch supervisor `SIGTERM`/`ESRCH`, Windows `PATH`/`watch`/read-only replacement, plugin catalog byte budget/update/review/lock handling, `benchpub`, `spec-card.sh`, `size-card.sh`, `fuzz-engine-state.mjs`, `update-website-bench.mjs`, and `install.{sh,ps1}`).

## [v0.1.0-beta.19] - 2026-12-23

### Added

- Add native Copy-on-Write (CoW) instance snapshots with hardware dirty-page tracking, sparse `Freeze`/`Thaw` serialization, `SnapshotPool`, and CLI `--preinit` support.
  ([#1123](https://github.com/wago-org/wago/pull/1123))
- Implement WebAssembly Stack Switching (`cont.new`, `cont.bind`, `suspend`, `resume`, `resume_throw`, `switch`) and enable it by default.
  ([#1129](https://github.com/wago-org/wago/pull/1129))
- Implement the WebAssembly Custom Page Sizes proposal (`memory` custom page sizes) and enable it by default.
  ([#1127](https://github.com/wago-org/wago/pull/1127))
- Add sharded zero-allocation futex wait/notify queues and lightweight green-thread `Spawn`, and enable WebAssembly Threads by default.
  ([#1125](https://github.com/wago-org/wago/pull/1125))
- Add DWARF guest trap symbolization and Linux `perf` map / `jitdump` emission for native profiling of JIT-compiled Wasm functions.
  ([#1121](https://github.com/wago-org/wago/pull/1121))
- Add deterministic fuel metering and live aggregate runtime memory accounting.
  ([#1122](https://github.com/wago-org/wago/pull/1122))
- Port the P-retaining `SIGURG` scheduler and full-context continuation to `linux/amd64` and `linux/arm64`.
  ([#1124](https://github.com/wago-org/wago/pull/1124))
- Add cross-platform, multi-target, and Actually Portable Executable (APE) standalone compilation (`wago compile` unified `--os`, `--arch`, `--target`, `--ape`, and `--compress` flags with common OS/arch aliases, multi-target folder output, and `gape`-backed APE packing with an interactive install prompt when missing), and distribute a universal `wago-installer.com` APE installer across canary artifacts, releases, and `install.sh` / `install.ps1`.
  ([#1111](https://github.com/wago-org/wago/pull/1111), [#1113](https://github.com/wago-org/wago/pull/1113), [#1115](https://github.com/wago-org/wago/pull/1115))

### Changed

- Remove the legacy WasmGC collector and make `SLUICE` (`GCProfileSluice`) the default collector across all runtime settings.
  ([#1126](https://github.com/wago-org/wago/pull/1126))
- Optimize `SLUICE` and `DREDGE` WasmGC execution on ARM64 and AMD64.
  ([#1128](https://github.com/wago-org/wago/pull/1128))
- Optimize cold compile latency, RailIR alt-home spill packing, SIMD array/DAG pre-loop vectorizers, and steady-state codegen across ARM64 and AMD64.
  ([#1110](https://github.com/wago-org/wago/pull/1110), [#1116](https://github.com/wago-org/wago/pull/1116), [#1117](https://github.com/wago-org/wago/pull/1117))
- Precompute module-level `immutablePreparedIndex` on ARM64 so `call_indirect` table proofs run in O(1) instead of O(N) per call site (cutting 21k-function `.NET AOT` compile times from >60s to ~1.2s).

### Fixed

- Repair Wasm branch-hint decoding, table64 indirect calls, WasmGC initialization and exact frame root maps, ARM64 RailIR GC root liveness / LICM / caller-pin preservation / tail-call ref-reg ABI, 4 KiB GC cage chunk alignment on `linux/amd64`, non-guardpage AMD64 register exhaustion retry, and `darwin/amd64` + `linux` TinyGo runtime support — achieving 100% pass across all 13,034 GLORP workloads and the full `wasm.fyi` public + `scorp` corpora.
  ([#1118](https://github.com/wago-org/wago/pull/1118))
- Authenticate GitHub API release/update requests (`WAGO_GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token`), report actionable 403 rate-limit diagnostics, and honor `--channel` / the active channel (`canary` / `beta`) in `wago update manager`.
  ([#1114](https://github.com/wago-org/wago/pull/1114))

## [v0.1.0-beta.18] - 2026-12-16

### Added

- Gate optional AMD64 (`sse`, `bitcount`, `bmi`, `avx`, `fma`, `avx2`, `avx512`) and ARM64 (`lse`, `pmull`) CPU feature families behind host detection, `wago config` (`cpu.*`), CLI flags (`--cpu-baseline`, `--cpu-<family>`, `--no-cpu-<family>` on `wago run` and `wago compile`), `RuntimeConfig` methods, and build tags (`wago_cpu_baseline`, `wago_no_cpu_<family>`), with runtime CPU requirement validation for compiled and standalone artifacts.
  ([#1107](https://github.com/wago-org/wago/pull/1107))
- Re-implement WasmGC with a shared Railshot GC ABI, uniform 32-bit `WasmRef` object layout, 16 GiB virtual cage with a 64 KiB null guard page, and store-selectable collectors: `GCProfileBump` (pure bump allocator for short-lived workloads), `GCProfileSluice` (zero-thread copying nursery with stack-pooled locality), and `GCProfileDredge` (concurrent background collector for long-lived workloads).
  ([#1095](https://github.com/wago-org/wago/pull/1095))
- Add a P-retaining `SIGURG` scheduler with full-context ARM64 continuation on `darwin/arm64` to prevent OS thread proliferation under high CPU fan-out while keeping guest loops poll-free, and replace fixed 256/4096 mapping registry limits with growable append-only overflow segments on `darwin/arm64`, `linux/amd64`, and `linux/arm64`.
  ([#1103](https://github.com/wago-org/wago/pull/1103))

### Changed

- Slash peak RSS on Big Go and TinyGo via off-heap RailIR arenas, TinyGo `ScratchArena`, and sparse mega-function liveness.
  ([#1108](https://github.com/wago-org/wago/pull/1108))
- Add general-purpose ARM64 RailIR and runtime optimizations: full Wasm `v128` (`0xfd`) lowering in RailIR, software-pipelined streaming `memory.copy`/`memory.fill` using `LDNP`/`STNP`, inline local-global storage and private-global SSA promotion, NEON `i8x16.bitmask` tree reductions, hardware `PMULL` prefix-XOR, and loop layout/unrolling and scalar/flag-fusion passes.
  ([#1106](https://github.com/wago-org/wago/pull/1106))
- Optimize WasmGC compilation and execution across Railshot shared passes and ARM64/AMD64 backends for `SLUICE`, `DREDGE`, and `BUMP` collectors:
  - Enable `RailIR` SSA lowering for `struct.new*`, constant-length `array.new*`, callee-saved register allocation (`X21..X25`, `V8..V15`) across non-GC-ref intervals, direct register-ABI `call_ref`, statically-typed `ref.cast`/`ref.test` elision, SSA bounds/null-check elimination, LICM/CSE of GC metadata, and constant-index array folding.
  - Add shared WasmGC bytecode optimizations (closed-world `call_ref` devirtualization, tail-call promotion, and tail-recursion-to-loop lowering) gated strictly to modules requiring `CoreFeatureGC`.
  - Accelerate `BUMP` (`GCProfileBump`) while keeping it a pure bump allocator: geometrically growing contiguous bump slabs (`64 KiB` → `8 MiB`), inline large bump allocations (`<= 4 MiB`), instantiation-time const-expr pretenuring + post-`(start)` card-aligned high-water checkpointing (`CheckpointBumpInit`) enabling O(1) L1-hot clean-boundary rewinds, single-pass raw array/struct initialization, and zero-lock/zero-defer `BUMP` helper dispatch.
  ([#1101](https://github.com/wago-org/wago/pull/1101))
- Implement the Switchyard register allocation, regional optimization, and zero-syscall lazy instantiation architecture across ARM64 and AMD64:
  - Lift module-wide internal callee-saved ABI exclusions for tail calls (`return_call*`), exception handling (`try_table`), and WasmGC non-reference scalars, expanding ARM64 callee-saved GP capacity (`X19..X25`, plus `X27` in guard mode) and adding internal callee-saved GP support on AMD64 (`RBP`, `R12..R14`, plus `R15` in guard mode).
  - Add architecture-neutral Switchyard `MachineEnv`, `RegOwner`, declarative `RecipeHeader` + encoder write audit, `HomeHull` $O(H \log H)$ spill-slot packer, `railverify`, 9-reason `TrafficLedger`, Tarjan SCC wave analysis, 3-class loop residency planner, and Level-2 `RailIR` with phase-overlaid `91.25 / 395.50 / 891.00 KiB` arenas, deterministic blocking `1.25 MiB` `ArenaPool`, and offline-calibrated critical-path admission controller.
  - Enable Use-Gap Lending and EH/WasmGC-safe call-free loop leasing on ARM64 and register-only control-flow merges on AMD64.
  ([#1099](https://github.com/wago-org/wago/pull/1099))
- Add general-purpose Railshot codegen optimizations across ARM64 and AMD64, including callee-saved ABI/FP summaries, basic-block memory load caching, frame load forwarding, and improved loop-local leasing.
  ([#1098](https://github.com/wago-org/wago/pull/1098))

### Fixed

- Fix RailIR exit Phi metadata (`irPhiDesc.valID`/`block`/`typ`/`inCap`), backward Phi-source retargeting recursion (`noteValReg`) for fused `select` branch terminators on ARM64 and AMD64, and loop unrolling / semi-diamond trampoline invariants.
  ([#1109](https://github.com/wago-org/wago/pull/1109))
- Fix ARM64 RailIR miscompilations in `flagsOnly` fused `select` branch terminators, hole-aware inner-loop Phi coalescing with dependent rematerialization, and scaled-load host-base demotion.
- Fix ARM64 and AMD64 register-allocation, prologue move-ordering, and spill-slot lifetime bugs, and decouple `funcSigLocalRegABI` from the TinyGo host prepared-entry argument cap so wide-parameter `call_indirect` table descriptors match the internal register ABI.
  ([#1105](https://github.com/wago-org/wago/pull/1105))
- Fix soundness, concurrency, signal/guard-page, public Go API, and CLI/manager/standalone bugs across compiler backends (ARM64/AMD64/RISC-V 64), runtime scheduler/overflow registries, WasmGC fast paths, and CLI commands (`wago run`, `wago compile`, `wago init`, `wago cache`, `wago version`, `wago module`, `wago config`).
  ([#1104](https://github.com/wago-org/wago/pull/1104))
- Fix WasmGC collector, ABI, and optimizer soundness issues across ARM64, AMD64, and shared passes (concurrent sweep/evacuation card clearing, SATB barrier register preservation, `table.fill`/`table.grow`/`array.new_elem` barriers, closed-world externref/funcref checks, multi-memory memarg decoding, `rec`-group-local type resolution, and typed-reference `0x63`/`0x64` blocktype decoding in GC root-map/leaf scanners), and enforce full-footprint 64 KiB hardware null-guard bounds (`offset + access_width <= 65536`) with formalized SATB/card-mark separation and `base + delta` derived pointer re-derivation.
  ([#1101](https://github.com/wago-org/wago/pull/1101))

## [v0.1.0-beta.17] - 2026-12-10

### Fixed

- Avoid register exhaustion on AMD64 and ARM64 by evicting cached global
  pointers under pressure. ARM64 can also release its store-forwarding
  cache when the allocator needs a register.
  ([#1096](https://github.com/wago-org/wago/pull/1096))
- Prevent ARM64 compiler panics when merging control flow with pinned locals
  above index 63. The packed state now covers all 256 eligible local indices.
  ([#1097](https://github.com/wago-org/wago/pull/1097))

## [v0.1.0-beta.16] - 2026-12-09

### Added

- Run WASI Preview 2 and Preview 3 command components with `wago run` when
  the matching provider plugin is installed. Add the plugin command contract
  and expose the Core features used by a module through `Compiled.RequiredFeatures()`.
  ([#1084](https://github.com/wago-org/wago/pull/1084))
- Compile eligible functions on first use on AMD64, ARM64, and RISC-V 64.
  Railshot emits code into incremental JIT slabs and uses off-heap arenas for
  compiler storage. Disable lazy compilation with `WithLazyCompilation(false)`
  or `WAGO_LAZY_COMPILE=0`.
  ([#1086](https://github.com/wago-org/wago/pull/1086))

### Changed

- Reduce memory use and improve TinyGo compilation and execution on ARM64 and
  AMD64. Defer runtime configuration allocations and preserve native fast
  paths for TinyGo builds.
  ([#1092](https://github.com/wago-org/wago/pull/1092))
- Reuse decoded and validated module data when selecting the lazy or eager
  compiler path, and reduce hashing overhead for type and code-image metadata.
  ([#1089](https://github.com/wago-org/wago/pull/1089))
- Add general population-count loop lowering on AMD64 and RISC-V 64, and
  remove workload-specific ARM64 loop matchers.
  ([#1090](https://github.com/wago-org/wago/pull/1090))
- Instantiate eligible modules lazily and reuse warm linear-memory mappings
  and arenas across instances to reduce repeated instantiation cost.
  ([#1088](https://github.com/wago-org/wago/pull/1088))
- Improve AMD64 execution with vectorized integer reductions, faster constant
  floating-point division, and bounds-check reuse. Linux AMD64 Go builds now
  default to signal-based bounds checks. Use `WAGO_BOUNDS=explicit`,
  `WithBoundsChecks(BoundsChecksExplicit)`, or the `wago_no_guardpage` build
  tag to select explicit checks.
  ([#1085](https://github.com/wago-org/wago/pull/1085))
- Reduce compilation churn with compact validation tables, reused ARM64 operand
  storage, and deferred native-code mapping. Add a reproducible Linux ARM64
  benchmark preset for measuring peak RSS through compilation and execution.
  Extend compact operand storage and compiler scratch reuse to AMD64 and
  RISC-V. On Linux RISC-V, emit large native-code images into file-backed
  mappings and reuse those mappings at first execution. Use precise garbage
  collection for managed TinyGo builds on Linux AMD64.
  ([#1082](https://github.com/wago-org/wago/pull/1082))
- Shrink standalone Wasm executables by linking only the runtime paths used
  by each compiled image. Reduce the size of the standard and minimal runtime
  binaries shipped with Wago.
  ([#1079](https://github.com/wago-org/wago/pull/1079),
  [#1080](https://github.com/wago-org/wago/pull/1080))
- Speed up eligible ARM64 search loops with guard-page bounds checks by
  unrolling conditional backedges.
  ([#1077](https://github.com/wago-org/wago/pull/1077))
- Reduce AMD64 compile overhead by reusing established control merge state.
  ([#1076](https://github.com/wago-org/wago/pull/1076))
- Improve TinyGo execution on ARM64 with shorter call trampolines, bounded
  recurrence lowering, and bounds-check reuse in task-native loops. Enable
  LSE atomics in managed Darwin ARM64 TinyGo builds.
  ([#1075](https://github.com/wago-org/wago/pull/1075))
- Improve ARM64 execution with faster loop lowering, conditional arithmetic,
  and SIMD splats. Enable guard-page bounds checks on Darwin ARM64 with TinyGo.
  ([#1074](https://github.com/wago-org/wago/pull/1074))
- Improve TinyGo compilation and prepared-call latency on AMD64 and ARM64.
  Extend the AMD64 operand-storage and prepared integer-call optimizations
  to standard Go.
  ([#1073](https://github.com/wago-org/wago/pull/1073))
- Reduce peak process memory on ARM64 with compact operand storage, reusable
  compiler scratch, and deferred native-code mapping. Reclaim sparse
  linear-memory pages more selectively on Linux ARM64.
  ([#1073](https://github.com/wago-org/wago/pull/1073))
- Share TinyGo ARM64 entry thunks, shorten prepared calls, and batch
  active-data initialization for privately owned instances. Reuse resident
  initializer pages on Linux AMD64.
  ([#1073](https://github.com/wago-org/wago/pull/1073))
- Avoid copying entire GC struct field lists for each access or construction
  during validation, preventing allocation amplification from repeated accesses.
  ([#1039](https://github.com/wago-org/wago/pull/1039))
- Build and index the CLI settings catalog once per process so feature and
  optimization settings are faster to look up.
  ([#1071](https://github.com/wago-org/wago/pull/1071))

### Fixed

- Report native-code parity only when both cold benchmark samples export their
  complete code image, and record code size before and after the first result.
  ([#1091](https://github.com/wago-org/wago/pull/1091))
- Build release binaries with Go 1.27.4 to pick up upstream security fixes.
  ([#1079](https://github.com/wago-org/wago/pull/1079))
- Detect ARM64 `v128.const` and `i8x16.shuffle` instructions when selecting
  candidates for the vector constant cache.
  ([`28f95dd91`](https://github.com/wago-org/wago/commit/28f95dd911df978ae360daa8452528a0026190bd))
- Retry TinyGo runtime installs from source with the Go version reported by
  TinyGo when the host Go toolchain is too new.
  ([`a36630aa7`](https://github.com/wago-org/wago/commit/a36630aa7801a77607b81928b1b7a694564c3edf))
- Generate standalone modules with their own compiled-code finalizer.
  ([#1075](https://github.com/wago-org/wago/pull/1075))
- Run `ref.cast` and `br_on_cast` against the abstract `func`, `extern`, and
  `exn` hierarchies (including `noextern`, `nofunc`, and `noexn`) instead of
  trapping or rejecting the module at compile time.
  ([#1069](https://github.com/wago-org/wago/pull/1069))
- Allow `elem.drop` of declarative and passive element segments in AMD64 GC
  modules that use array helpers.
  ([#1069](https://github.com/wago-org/wago/pull/1069))
- Use 8-byte entries for `exnref`, `nullexnref`, and `nullexternref` tables in
  AMD64 and ARM64 code. Growing or filling such a table wrote 32-byte entries
  past its storage, corrupting adjacent tables or crashing. Non-null
  `exnref` values can now be read back from a table.
  ([#1069](https://github.com/wago-org/wago/pull/1069))
- Publish ARM64 module-pinned globals before `throw` and `throw_ref` so caught
  exceptions preserve earlier `global.set` writes.
  ([#1069](https://github.com/wago-org/wago/pull/1069))
- Capture AMD64 register-call results in spill slots when no free register
  remains, fixing compilation of calls returning three to seven integers under
  register pressure.
  ([#1069](https://github.com/wago-org/wago/pull/1069))

### Documentation and CI

- Consolidate CI around WebAssembly 3.0, corpus checks, TinyGo, and native
  RISC-V 64. Publish releases from the platform artifacts built and smoke-tested
  by the canary workflow.
  ([#1094](https://github.com/wago-org/wago/pull/1094))
- Refresh README performance and feature highlights, remove obsolete
  repository docs and root-level Go tests, and use tools on `PATH` for local
  RISC-V checks.
  ([`3f6cd1642`](https://github.com/wago-org/wago/commit/3f6cd1642bb7904939fa36a86f6d23dbf0ea6557))
- Qualify rewritten pushes to `main` when the previous tip is unavailable and
  give Linux and Windows standalone integration builds more time in CI.
  ([`8d524f50e`](https://github.com/wago-org/wago/commit/8d524f50e2de291d6c5be678af9f5b75ce260034),
  [`4fc75cdad`](https://github.com/wago-org/wago/commit/4fc75cdada0b5455e6449bff1e86276c138b77c8))
- Replace the README header with light and dark dot-matrix banners.
  ([`bd9f7b90c`](https://github.com/wago-org/wago/commit/bd9f7b90cf09994bec99ca9470f3090f1cec4db1))
- Retry benchmark dependency downloads before native platform tests.
  ([`bb52c2c87`](https://github.com/wago-org/wago/commit/bb52c2c879fc20c7bcb50cbfe676f98d6f693bfb))
- Hide the closing thank-you in the pull request template.
  ([`5771e817f`](https://github.com/wago-org/wago/commit/5771e817f163e0c80b8f4797a8fd8b12c195e8ef))
- Restore cross-platform checks by restricting ARM64 idle-control code to
  ARM64 and accounting for released compiler scratch in the retained plugin
  context test.
  ([`09b317def`](https://github.com/wago-org/wago/commit/09b317def9c35785b4a0e18d98e04915c5d39f82))
- Require pull request titles to follow the `type: description` or
  `type(scope): description` format in CI.
  ([`0204de40c`](https://github.com/wago-org/wago/commit/0204de40ca2eeb704e2f7b87c957016d200d101b))

## [v0.1.0-beta.15] - 2026-11-18

### Changed

- Use guard-page (signals-based) memory bounds checks by default on Darwin
  ARM64 (except TinyGo), without the `wago_guardpage` build tag.
  `WAGO_BOUNDS=explicit` or `WithBoundsChecks(BoundsChecksExplicit)` restores
  explicit checks. ([#1070](https://github.com/wago-org/wago/pull/1070))
- Improve general ARM64 and AMD64 code generation and compilation, including
  guarded loops, vector operations, bounds checks, register use, local-state
  preservation, and integer arithmetic.
  ([#1054](https://github.com/wago-org/wago/pull/1054))
- Improve AMD64 integer maps, branches, and register-resident expressions while
  preserving checked scalar fallback for unsupported loops.
  ([#1058](https://github.com/wago-org/wago/pull/1058))

- Improve AMD64 WasmGC casts and allocation-heavy execution, including stable
  throughput heap backing on Linux, while retaining checked fallback paths.
  ([#1059](https://github.com/wago-org/wago/pull/1059))

### Fixed

- Preserve GC roots for typed block results and reference tail calls, and
  invalidate stale inlined and projected reference facts before they can
  suppress required cast traps.
  ([#1059](https://github.com/wago-org/wago/pull/1059))
- Never reuse an ARM64 indexed X16 address across a branch target. A `br_table`
  case or loop entry could previously reach the access with X16 holding the
  jump-table address, crashing guarded builds with SIGBUS.
  ([#1070](https://github.com/wago-org/wago/pull/1070))
- Release and reacquire the invocation's actual execution lease when a retained
  host callback uses a foreign control frame, including under profiling.
  ([#1065](https://github.com/wago-org/wago/pull/1065))
- Preserve required ARM64 memory-bounds traps after fused conditional local
  assignments replace a previously boolean value.
  ([#1064](https://github.com/wago-org/wago/pull/1064))
- Match reference-typed global imports by their exact subtype.
  ([#1038](https://github.com/wago-org/wago/pull/1038))

## [v0.1.0-beta.14] - 2026-11-11

### Breaking

- License Wago Source Code Form under MPL-2.0, with source headers and retained
  third-party license notices. ([#1052](https://github.com/wago-org/wago/pull/1052))

- Remove the `.wago` native-code artifact format, compiled-module serialization
  and loading APIs, `wago build`, the automatic compiled disk cache, and the
  `wago_precompiled` build profile. Use the original `.wasm` source instead;
  existing artifacts cannot be migrated. `wago compile` still builds standalone
  executables containing machine code and the runtime, without a Wasm compiler.
  ([#1033](https://github.com/wago-org/wago/pull/1033))

### Fixed

- Preserve live AMD64 locals across plain and weighted byte reductions under
  register pressure. Checked builds now protect incoming local pins throughout
  the raw fast path, including after allocator metadata changes.
- Initialize the module context in ARM64 internal-call execution fixtures,
  keeping stack-fence checks independent of Go's inherited register values.
- Keep AMD64 scalar-loop select-to-branch rewrites opt-in until their branch
  predictability is proved; generic loops retain conditional moves by default.
  Continue unrolling proved register-only selection bodies without rewriting
  their conditional moves. Convert only proved low-two-bit tests of constant-step
  counters by default: each of the four unrolled sites has a fixed outcome
  across loop groups. Other branch rewrites remain opt-in.
- Bound ARM64 scalar branch-loop trap, relocation, and exit metadata proofs.

- Preserve ARM64 operand trap order when a later `if` condition can also trap.
- Bound AMD64 and ARM64 scalar-loop metadata proofs, avoiding quadratic
  compilation work when many small loops share pending outer exits.
- Restore relinquished AMD64 parameter pins before self-tail loop edges.
- Preserve unreachable inline continuations on ARM64 and AMD64 when a
  nonreturning tail helper follows a retained caller operand.

- AMD64 and ARM64 discard `try_table` handlers on `return`, so a throw after
  the call is caught by the caller's handler instead of the returned frame's.
- Keep the value of a fused ARM64 compare stored by `local.tee` and consumed
  by `br_if` on the taken edge in functions that make calls; the branch target
  read the local's previous value from its stack slot.
- Preserve plugin package compatibility constraints, subpackages, optional
  metadata, and unchanged author details when rerunning `wago init --plugin`.
- Preserve deferred load addresses derived from pinned mutable globals on
  ARM64, including loads kept live across guest stack-pointer updates.
- Compile ARM64 memory operations at large valid directory indexes by forming
  an encodable entry address before loading or updating its fields.
- Compile large ARM64 functions whose conditional branches exceed 1 MiB by
  retrying with space for long branches. Fixes PDFium chromium/8111 compilation
  ([#1013](https://github.com/wago-org/wago/issues/1013)).
- Mask narrow AMD64 plugin recipe results when a recipe returns its input
  directly, preserving the declared logical bit width.
- Keep the required atomic length read when an oversized memory64 shared grow
  request fails in the Go helper.

- Preserve denied plugin authorities when their requests are unchanged, so
  removing another plugin succeeds without granting previously denied access.

- Use an allocated scratch register for AMD64 prefix spill moves. Checked
  builds no longer reject a temporary borrow of a live load-address register.

- Bound portable instruction stack classification to linear work for shared
  recipe subexpressions, while retaining their general native lowering.

- Allow up to 32 nested synchronous host calls under standard Go so component
  adapter chains can cross more than four boundaries. TinyGo retains its
  three-call limit for fixed host stacks. Size parked GC callback and root storage
  for the outer callback plus every permitted reentry.
- Detect register clobbers during RV64 address, store, compare and paired-FP
  input preparation in checked builds.

- Match immutable reference-global imports by their exact Wasm subtype, allowing
  `i31ref` globals to satisfy `eqref` and `anyref` imports while preserving
  mutable-global invariance and nullability checks.

- Preserve deferred load addresses derived from pinned mutable globals on
  AMD64, including Go-style exported function stack wrappers.

- Give imported start callbacks an invocation identity and parent context so
  authorized callbacks can initialize another instance through `InvokeFromHost`
  and observe instantiation cancellation and deadlines.

- Preserve deferred memory-load addresses when AMD64 binary operations write
  directly into a hinted register, fixing incorrect results in inlined C++
  wrappers with stack-based arguments.

- Release owned shared-memory backing and invocation control separately when
  instantiation fails, preventing leaked native mappings and duplicate cleanup.
- Preserve AMD64 atomic store, RMW, and compare-exchange operands when deferred
  address or value shifts reuse a fixed register under register pressure.

### Changed

- Prioritize direct integer call dispatch while retaining GC admission and
  fallback behavior. ([#1055](https://github.com/wago-org/wago/pull/1055))
- Keep independent AMD64 selection-arm address calculations lazy when
  temporary ownership and condition operands permit.
- Feed small AMD64 integer selection masks directly into byte TEST flags.
- Unroll bounded AMD64 register selection loops with a separate conditional
  branch for each copy, preserving exit tests and dirty i32 carrier behavior.
- Branch directly to call-free AMD64 empty `br_table` block ends after
  reconciling locals and operands, preserving prefixes and index traps.
- Shorten AMD64 unsigned i32 constant division and remainder add corrections
  with exact wide reciprocals, including inputs with dirty high carrier bits.
- Select bounded nontrapping AMD64 integer `if` expressions without a
  structured branch merge, preserving earlier operand traps.
- Forward caller locals into bounded read-only AMD64 scalar integer helpers,
  avoiding private parameter stack copies while preserving get-time values.
- Derive ARM64 unrolled scalar-loop counters from a private group base when
  existing entry alignment provides a safe snapshot slot, retaining every
  exit and division trap without increasing native code size.
- Retain operands through bounded pure ARM64 integer conditionals and unroll
  small register-only loops containing conditional selections and bit masks.
- Speed up AMD64 integer multi-value code by retaining tuple results and loop
  parameters in registers, simplifying wrapping arithmetic and grouping proved
  loop updates. Preserve zero-trip and partial exits, local initialization and
  trap behavior.
- Reuse caller result registers in bounded ARM64 integer tuple helpers and omit
  unsigned-remainder local restores when a forward suffix proves them unread.
- Avoid redundant ARM64 register transfers in bounded unsigned-remainder loops,
  preserving early exits, visible locals and wrapping iteration counters.
- Remove obsolete cooperative-poll padding from ARM64 poll-free loop headers.

- Keep bounded AMD64 integer block parameters and private tuple-helper inputs
  in registers, and unroll short register-only post-tested integer loops while
  retaining every iteration's exit check.

- Retain immutable ARM64 caller operands across bounded private integer-tuple
  control flow, including nested fallthrough blocks and trapping callees.
- Reuse proved ARM64 pinned-local entry guards at bounded loop backedges when
  unrolling is unavailable, retaining zero-iteration checks and every body site.
- Borrow immutable ARM64 loop constants directly for immediate read-only
  multiply-add inputs instead of reloading them inside the loop.
- Reuse immutable ARM64 loop constants for unsigned I32 reciprocal multipliers,
  including call-free loop scopes in functions with guest calls.
- Shorten ARM64 constant integer division/remainder and multiply-add sequences
  with exact-width shifted arithmetic, preserving signed, overflow and alias
  behavior.
- Keep ARM64 integer block parameters and surrounding operands resident through
  bounded nested straight-line blocks.
- Return bounded ARM64 straight-line integer pairs directly in result registers.
- Inline bounded ARM64 integer-pair helpers in loops, keeping pure tuple results
  deferred and forwarding read-only parameter locals.
- Keep bounded ARM64 integer loop parameters in pinned local homes and align
  functions called from loops to preserve hot entry placement.
- Inline bounded ARM64 integer tuple leaves with structured control when the
  caller can eliminate all calls, preserving private-local initialization.
- Unroll bounded ARM64 register-only integer induction loops, checking each
  iteration and preserving the exact induction value on early exits. Unroll
  small register-only loops with a forward exit while retaining every exit test.
  Combine independent iteration-counter updates across each group and restore
  the exact count on partial exits.
- Keep inlined ARM64 integer pairs in registers when a bounded leaf consists
  of a pure integer condition and local-only result arms.
- Fold repeated ARM64 I32 local terms into one shifted add when their exact
  modular coefficients fit, preserving captured values and trapping operands.
- Reuse an immediately preceding ARM64 zero-exit guard for one integer
  division or remainder assignment, retaining overflow checks and later traps.
  Unroll register-only unsigned-division loops while retaining each exit test.
- Keep bounded ARM64 integer-pair loop continuations on the fallthrough path
  and defer local-only exit results. Unroll these loops while preserving every
  exit test, and exchange pair register roles across parallel additions when
  all early exits can restore the original local homes. Use a conditional
  backedge for these alternating pairs to avoid a separate branch per group.
- Retain inlined ARM64 integer tuple results across a fallthrough-only helper
  boundary, and assign immediate caller locals before copying private results
  into temporary registers. Preserve ordinary merges for returns and branches
  to the helper boundary.
- Select pure inlined ARM64 integer pairs directly into two distinct caller
  locals when their dedicated registers cannot overwrite either arm's sources.
  Preserve pending reads of the caller's old values before the selections.
- Keep eligible AMD64 integer self-tail calls in register loops, resolve private
  immutable table targets, and inline small numeric self-tail and two-function
  tail cycles. Specialize constant entry arguments and reuse proved branch flags,
  including bounded register-only work before a repeated dynamic comparison.
  Keep single inline results in registers when a pure caller can spare a private
  tail-local register.

- Keep eligible ARM64 self-tail calls in native register loops, including
  private immutable table targets and small numeric helpers inlined into callers.
  Reuse loop constants and reduce integer argument transfers and return branches.

- Accept equal canonical GC type IDs before loading subtype intervals in AMD64
  native casts, tests, and branch casts.

- Execute branch casts to defined struct/array types, i31, and none in native
  AMD64 and ARM64 code. Preserve reference identity and helper fallbacks.
- Run GC `ref.test` and `ref.cast` checks for null and compact i31 values
  directly on AMD64 and ARM64 for i31 and none targets. Preserve checked
  helper paths for object and foreign reference values.
- Speed up AMD64 constant division/remainder pairs, scalar selects, predicate
  shifts, and contiguous SIMD byte shuffles.
  ([#895](https://github.com/wago-org/wago/pull/895))
- Use two SIMD lanes for admitted pure integer reduction loops on Linux AMD64
  with SSE4.1, with scalar execution below 16 iterations and for rejected loops.
  ([#895](https://github.com/wago-org/wago/pull/895))
- Add opt-in pure integer select branches through `WAGO_AMD64_PURE_SELECT=1`;
  keep them disabled by default because unpredictable conditions can regress.
  ([#895](https://github.com/wago-org/wago/pull/895))
- Return dynamic shared atomic-wait mismatches in native AMD64 and ARM64 code
  for indexed memories and memory64. Preserve overflow/alignment/bounds traps
  and use the synchronized queue helper for matching values.
- Keep small uniform `array.new` allocations with run-time lengths in native
  AMD64 code. Larger arrays retain the checked helper fallback.

- Let AMD64 small arrays use an existing native struct handle batch and nursery
  bump. Mixed constructors no longer require a Go refill at every array.
- Drop nonzero element segments in native AMD64 code when GC array helpers are
  enabled. Keep checked-root cleanup for segment zero in the helper.
- Handle shared memory growth with a statically impossible delta in native
  AMD64 and ARM64 code while retaining the required atomic length read.
- Use native custom plugin lowerings for imported `return_call` on AMD64 and
  ARM64, with the existing handler fallback and return-frame rules.

- Compile bounded portable scalar plugin recipes to ARM64 instructions, preserving
  exact import identity and the portable fallback for larger or unsupported contracts.
- Adapt native struct handle reservations to batch use. Mixed struct/array code
  cancels small batches; sustained struct allocation recovers the configured
  maximum without changing the native allocation ABI.

- Add checked allocation-mix workloads and collector benchmarks for native
  struct batches canceled by array allocation helpers.
- Keep AMD64 `v128` array loads and stores in native code with checked handles,
  type identity, bounds, and object extents. Add a visible V8 timing comparison.

- Detect writes to live deferred-load address registers, cached global-cell
  pointers, and forwarded store values in the AMD64 and ARM64 compilers when
  `wago_regalloccheck` is enabled. Also guard inputs during address preparation
  in the common scalar store path and during second-input preparation in `fbin`
  and `fbinInto`.
- Resolve adjacent final GC casts and numeric, packed, or vector struct field
  reads once in native AMD64 code. Preserve the original cast and null traps.
- Simplify scalar floating self-comparisons with full-width booleans and no GP temporary.
  Fuse ARM64 and Linux AMD64 scalar float comparisons into immediate branches and
  integer selections, including boolean inversion, without materializing an intermediate
  integer boolean.
  Write ARM64 scalar abs/neg local assignments directly with native instructions,
  and lower copysign to one sign mask plus bitwise select, preserving NaN payloads.
  Write AMD64 scalar abs/neg/copysign local assignments directly, avoiding result
  copies, and simplify copysign with identical inputs without altering signaling NaNs.

- Combine bounded ARM64 scalar shift and mask pairs with existing bitfield
  encodings, including masks applied before an unsigned right shift.
- Reuse ARM64 variable-shift source and count registers in ordinary scalar
  lowering.

- Prepare native reservations only when the active backend has a matching
  consumer, avoiding unused ARM64 live-struct and large-array batches. Retain
  one reserved identity for proven-dead ARM64 scalar constructors.

- Preserve invocation cancellation between reduced GC allocation batches and
  slow per-object allocations.

- Keep ordinary complete-loop and constructor/fill GC lowering, plus checked
  helper-based dynamic array copies, in the lean TinyGo runtime to meet its
  existing size budget.

- Return dynamic shared `memory.grow` zero queries in native AMD64, ARM64,
  and RISC-V (threaded memory) code while preserving atomic size visibility
  and nonzero growth checks.

- Prepare one checked native identity for proven-dead GC batches on both
  backends, avoiding unused live-object handle refills at collection.

- Port checked GC induction reductions and prepared invocation paths to AMD64,
  sharing allocation accounting and admission checks with ARM64.

- Share sparse scans, occupied-block major collection, survivor-aware nursery
  policies, zero-live recycling, and bounded native handle batches across
  AMD64 and ARM64. Use exact local roots on both backends outside EH paths.

- Unify ARM64 and AMD64 GC helper dispatch without overlapping helper IDs.

- Recycle zero-live AMD64 nursery identities in one batch while preserving
  cleanup for owned storage and exact-capacity free lists.

- Retain a checked AMD64 WasmGC object address across selected reads of other
  objects, using a bounded compiler scan and the existing safety checks.

- Keep ordinary AMD64 GC constructor selection and individual dead allocations
  in the lean TinyGo build to meet the CLI size limit. Other builds retain the
  specialized paths.

- Accelerate ARM64 WasmGC scalar constructor reads, small numeric array
  allocation and access, array fills, i31 round trips, and proven nonescaping
  scalar-struct, uniform-array, and unsigned i31 induction sums. Preserve
  allocation accounting, collection policies, and checked helper fallbacks.

- Accelerate AMD64 WasmGC allocation, array operations, subtype casts, and
  i31 round trips with specialized generated paths, bounded native-handle
  batches, and survivor-aware nursery management. Preserve the existing Go
  fallbacks and collector safety checks.

- Compile general array length reads to checked AMD64 and ARM64 instructions,
  with the existing helper for invalid handles and exact traps.

- Return from AMD64 and ARM64 atomic wait mismatches and empty notify calls
  before the Go-call argument setup. Preserve memory ordering for zero-count
  notify and keep matching dynamic waits on the synchronized helper path.


### Added

- Add an opt-in operand-aware native comparison diagnostic with bounded Wasm
  capture, source anchors, explicit opaque-byte coverage and focused test recipes.
  It requires the `wago_nativecompare` build tag.
  ([#911](https://github.com/wago-org/wago/pull/911))
- Add Linux RISC-V64 runtime and release support.
  ([#962](https://github.com/wago-org/wago/pull/962))
- Add Linux AMD64 and ARM64 integer conditional-join regression profiles with
  independent result checks, native placement controls, and compile/execution
  benchmarks.
  ([#881](https://github.com/wago-org/wago/pull/881))
- Add bounded first/second prepared-call lifecycle diagnostics with guest state
  controls, explicit setup boundaries and consistent per-batch metrics.

## [v0.1.0-beta.13] - 2026-10-15

### Changed

- Share validated immutable native callback wrappers across instances. Each control
  frame retains the code; closing the last owner releases its mapping.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Hoist validated native i32 import guards for fixed shared-memory ARM64 loops, keeping
  admitted arguments/results in registers while preserving imported calls and the
  complete Go/foreign fallback. ([#963](https://github.com/wago-org/wago/pull/963))

- Forward an immediately repeated plain i32 load from its identical store in one defined
  fixed-size shared memory32 on ARM64. Preserve the store and its bounds/trap; atomic,
  host-boundary and profiling cases keep their required access paths. The
  `store-forward` optimization selection controls this lowering.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Select a guarded native body once at entry for bounded integer loops over identical
  scalar import aliases on ARM64. Keep every original callback call, the complete
  Go/foreign fallback, artifact admission, and optimization policies.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Reduce proven scalar host-import overhead with register arguments and cached dispatch
  metadata on ARM64, and smaller rooted callback resume state on both native backends.
  Fixed shared integer guests use the existing integer context bridge only when the
  whole-module proof and binding guards hold; ARM64 direct Go dispatch preserves the
  original callback and honors its rollback policy.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Cache stable shared-memory backing addresses on amd64 and arm64 while continuing to
  read live atomic extents. `shared-memory-base` selects the lowering independently;
  helper/context returns reestablish the backing cache.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Prove aligned constant atomic addresses against declared memory minimums on amd64 and
  arm64, retaining runtime checks where the proof fails. `atomic-static-bounds` selects
  this optimization independently. ([#963](https://github.com/wago-org/wago/pull/963))

- Use single-instruction acquire/release LSE atomics for arm64 RMW and compare-exchange
  when supported by the host. Preserve exclusive-loop fallback through `atomic-lse`, and
  persist CPU requirements for artifact admission.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Resolve literal zero-timeout shared-memory waits in native code, preserving
  alignment/bounds trap order and retaining the parking helper for other waits.
  `atomic-wait-zero-timeout` selects the lowering independently per compile.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Reuse exception payload summaries across functions on AMD64 and ARM64 to reduce
  compilation work for modules with many tags and `catch_all_ref` handlers.
  ([#837](https://github.com/wago-org/wago/pull/837))

- Improve ARM64 execution with guarded scalar and vector loop lowering, bounded register
  reuse, borrowed operands, indexed address reuse, exact integer dot and
  absolute-difference reductions, min-plus updates, independent floating-point maps,
  vector unrolling, scoped constants, static table-address bounds and arithmetic/branch
  simplification. Each optional lowering has strict admission checks and a
  per-compilation rollback option. Reduce compilation overhead with linear option
  resolution, cheaper loop/local-state scans and sufficient native image capacity to
  avoid reallocating dense large modules.
  ([#943](https://github.com/wago-org/wago/pull/943))

- Admit exact typed i64 synchronous host callbacks to the private prepared integer route
  when the bounded-work and detached-context proofs hold. Other callback shapes retain
  their existing route; each synchronous host binding grows by one function-value slot.
  ([#939](https://github.com/wago-org/wago/pull/939),
  [#940](https://github.com/wago-org/wago/pull/940))

- Reduce ordinary, prepared numeric, and synchronous numeric host-call entry overhead by
  combining instance lifetime and invocation-gate admission, preserving close, callback
  publication, revocation, and waiter handoff.
  ([#908](https://github.com/wago-org/wago/pull/908),
  [#938](https://github.com/wago-org/wago/pull/938))

- Bound AMD64 compiler scratch growth by recycling operand arenas at proven-empty
  instruction boundaries, tracking control-frame eligibility in constant time and
  clearing only pointer slots written since the previous cleanup.
  ([#835](https://github.com/wago-org/wago/pull/835),
  [#890](https://github.com/wago-org/wago/pull/890))

- Reduce data-section decoding and execution-snapshot allocations with checked vector
  preallocation and compact immutable active-data records, preserving public data
  ownership and artifact encoding. ([#835](https://github.com/wago-org/wago/pull/835))

- Reduce AMD64 and ARM64 synchronous host-call round trips with bounded native bridges,
  private prepared owners, and specialized numeric marshalling. This adds 32 bytes to
  the instance plugin sidecar and about 192 KiB to stripped Go runtime binaries (63.3
  KiB for the minimal TinyGo runtime).
  ([#872](https://github.com/wago-org/wago/pull/872))

- Reduce repeated imported funcref retention scans and share source-root snapshots
  across imported tables and globals.
  ([#904](https://github.com/wago-org/wago/pull/904))

- Avoid quadratic recursive-group type-equivalence scans during validation.
  ([#902](https://github.com/wago-org/wago/pull/902))

- Reduce AMD64 branch-fold relocation cleanup and avoid duplicate ARM64 immediate store
  materialization. ([#903](https://github.com/wago-org/wago/pull/903),
  [#897](https://github.com/wago-org/wago/pull/897))

- Speed up profile sample resolution and Samply function metadata joins by indexing live
  images and repeated function lookups.
  ([#907](https://github.com/wago-org/wago/pull/907),
  [#900](https://github.com/wago-org/wago/pull/900))

- Improve AMD64 and ARM64 lowering for small straight-line blocks, constant vector
  fills, adjacent SIMD addresses, scalar lane extraction, and proven minimum-memory
  bounds. Fold repeated pure integer terms and retain eligible floating-point globals
  and loop constants on ARM64. Each optional lowering has an independent optimization
  selection. ([#963](https://github.com/wago-org/wago/pull/963))

### Added

- Execute shared `memory.grow` on amd64 and arm64, serializing growers and publishing
  the new extent only after guarded pages are accessible. Shared accesses and size
  queries read the live extent across active instances; constant-zero growth uses a
  native size query. Preserve quotas and codec reload.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Execute shared `memory.copy` and `memory.fill` on amd64 and arm64, with overlap-safe
  copying and bounds checks before writes. Use unrolled small constant operations
  against shared backing on both architectures.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Execute ordinary scalar and SIMD loads/stores against shared memory on amd64 and
  arm64, preserving exact float/vector bits and explicit bounds. Shared accesses use
  backing-directory addresses. ARM64 can forward an exact adjacent plain i32 store/load
  pair under the fixed-memory proof; other shared accesses keep their established
  load/store path. ([#963](https://github.com/wago-org/wago/pull/963))

- Execute `memory.size` against shared-memory backing on amd64 and arm64, including
  defined/imported memories and codec-loaded products. Admit `atomic.fence` in modules
  without linear memory. ([#963](https://github.com/wago-org/wago/pull/963))

- Execute defined shared memory with classic atomics and wait/notify, keeping shared
  backing separate from per-instance control. Preserve backing ownership across exports
  and producer close, and account for both native mappings.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Implement wide integer arithmetic with native amd64/arm64 carry chains and
  signed/unsigned widening multiplies, public feature selection, and persisted artifact
  requirements. Cover edge cases, register pressure, and trap order.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Expose compact import sections through `CoreFeatureCompactImports` and CLI discovery,
  independently of multiple-memory admission. Enable grouped imports by default without
  adding runtime metadata or changing native code.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Add signed/unsigned SIMD floor-average source checks, baseline benchmarks, and a
  bounded decoded corpus census. ([#875](https://github.com/wago-org/wago/pull/875))

- Add bounded AMD64 integer loop-state regressions with independent state/work checks,
  native layout controls, and paired compile/execution benchmarks.
  ([#882](https://github.com/wago-org/wago/pull/882))

- Add full-vector widening-multiply source-pair tests, prepared-call benchmarks, and a
  bounded decoded corpus census. ([#874](https://github.com/wago-org/wago/pull/874))

- Add mixed-scalar host-call checks across nested memory, global, and table changes,
  including nested traps and repeated resolved calls.
  ([#868](https://github.com/wago-org/wago/pull/868))

- Bind corpus child completion to loaded input identity and exact invocation evidence,
  with omitted-call and same-result substitution controls.
  ([#876](https://github.com/wago-org/wago/pull/876))

- Extend the opt-in `wago_regalloccheck` diagnostics with control-flow graphs, original
  source recipes, immutable constant identities, and checked emission journals on AMD64
  and ARM64. ([#807](https://github.com/wago-org/wago/pull/807))

- Expand cached bounded-host rejection recovery checks and portable CLI/compiler
  fixtures. Document the bounded Wasm-R3 corpus admission exclusions.
  ([#941](https://github.com/wago-org/wago/pull/941),
  [#912](https://github.com/wago-org/wago/pull/912),
  [#949](https://github.com/wago-org/wago/pull/949),
  [#861](https://github.com/wago-org/wago/pull/861))

### Fixed

- Order ordinary guest stores before the lock-free empty-notify check with a full memory
  barrier on AMD64 and ARM64, preventing missed waiter registration.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Preserve the invocation parent for Caller context resolution through foreign native
  imports without publishing identity under a shared producer control frame. Independent
  relays retain separate callback scopes and cancellation.
  ([#963](https://github.com/wago-org/wago/pull/963))

- Read Bash completion output synchronously while preserving nested arguments, candidate
  text, and file-completion fallback for empty results.
  ([#946](https://github.com/wago-org/wago/pull/946))

- Keep ARM64 i64x2 multiply lowering within five transient vector registers under
  pinned-local pressure. ([#874](https://github.com/wago-org/wago/pull/874))

- Keep indexed memory sizes and bounds coherent across aliased imports and native calls
  on AMD64 and ARM64. Recompile native artifacts to receive the fix.
  ([#944](https://github.com/wago-org/wago/pull/944))

- Report batched Wago and wazero execution benchmark allocations per operation, matching
  their timing units instead of reporting allocations per batch.
  ([#878](https://github.com/wago-org/wago/pull/878))

- Check encoded ARM64 register aliases in NEON shuffle and byte-movemask helpers so
  source and scratch overlap cannot bypass their guards.
  ([#888](https://github.com/wago-org/wago/pull/888),
  [#893](https://github.com/wago-org/wago/pull/893))

- Keep ARM64 integer call results in frame slots when local pins leave too few registers
  for all result copies. ([#862](https://github.com/wago-org/wago/pull/862))

- Invalidate stale vector facts after indexed AMD64 loads in the optional
  register-allocation checker, including encoded register aliases, without allocating
  temporary kill values. ([#860](https://github.com/wago-org/wago/pull/860))

- Key ARM64 worker adapter reuse by the memory-size register to prevent stale entry code
  when leaf and memory-access functions share a type.
  ([#866](https://github.com/wago-org/wago/pull/866))

- Rearm cancellation overwritten during Windows host calls and preserve canceled context
  errors on void invocation returns. ([#889](https://github.com/wago-org/wago/pull/889))

- Drop native mapping owners and borrowed views before releasing memory, preventing
  stale pointers from being scanned after Windows address reuse.
  ([#947](https://github.com/wago-org/wago/pull/947))

- Remove the fixed native frame-depth limit from GC root discovery while checking mapped
  stack bounds, including parked host activations across reentry.
  ([#898](https://github.com/wago-org/wago/pull/898))

- Preserve imported funcref producer lifetimes across finalization and failed
  instantiation; clear early unowned table writes during rollback.
  ([#904](https://github.com/wago-org/wago/pull/904))

- Deduplicate executable code-range registration on Linux and Darwin ARM64, avoiding
  premature exhaustion of the range table.
  ([#886](https://github.com/wago-org/wago/pull/886))

- Preserve session PATH entries when refreshing a PowerShell installation.
  ([#887](https://github.com/wago-org/wago/pull/887))

- Reject existing symlinks and non-directory project build-cache roots during cleanup
  and pruning. Concurrent path replacement remains outside this check.
  ([#885](https://github.com/wago-org/wago/pull/885))

- Resolve descriptor instruction type indexes within their recursive group and report
  absolute byte offsets for byte-backed decode errors.
  ([#884](https://github.com/wago-org/wago/pull/884),
  [#896](https://github.com/wago-org/wago/pull/896))

- Match custom instruction imports by their exact module/name pair, avoiding collisions
  when either component contains dots.
  ([#883](https://github.com/wago-org/wago/pull/883))

- Escape every textual perf-map symbol field to prevent format injection.
  ([#894](https://github.com/wago-org/wago/pull/894))

- Preserve mixed scalar host-call results, restore pinned locals/globals after result
  loads, and prevent general-purpose allocation from spilling floating-point registers
  on ARM64. Reject out-of-range adapter PC-relative address patches.
  ([#868](https://github.com/wago-org/wago/pull/868),
  [#899](https://github.com/wago-org/wago/pull/899))

- Align the installer module dependency and workspace replacement with beta.13 so
  release qualification accepts the requested version.

## [v0.1.0-beta.12] - 2026-10-07

### Changed

- Reduce AMD64 compilation allocations and repeated work in immutable-table
  analysis, adapter grouping, spill tracking, local realization, and barriers.
- Avoid callback-context allocations and cancellation watchers for synchronous
  re-entry from invocations with no cancellation or deadline signal.
- Keep native profiling and compiler diagnostics out of ordinary builds;
  enable them with `wago_profile` and `wago_codegenstats` build tags.
- Raise release size limits to 12 MB for Go builds and 3 MB for TinyGo.
- Reuse both AMD64 hardware divide results for adjacent division/remainder
  pairs on the same local operands, reducing dependent-pair latency.

- Emit one AMD64 immediate store for i64 constants representable as a signed
  imm32, and shorten guarded constant-store register lifetimes under pressure.
- Improve AMD64 execution with bounded local and caller register reuse, direct
  branch-result transfers, memory operands, and scalar/vector loop lowering.
- Reduce compilation work by skipping GC conversion scans for validated non-GC
  modules and synchronizing only the globals assigned to physical registers.
- Reuse owned integer shift operands and an additional revocable local register
  in admitted straight-line AMD64 functions.

### Added

- Add opt-in native profiling commands to record workloads, inspect hot
  functions and instructions, compare captures, and view invocation timelines.
- Add compile-time register-transfer and immutable-register lifetime checks
  for AMD64 and ARM64 through the `wago_regalloccheck` build tag, plus a bounded
  control-flow verification core.
- Add an experimental shared scalar compiler path for AMD64 and ARM64.
- Add Wazy to the cross-runtime benchmark corpus and publish its results.
- Add AMD64 bounds-proof invalidation tests and compile/execution benchmarks.

- Add rejection controls for omitted native padding and artifact metadata.

- Add host-event timing-boundary and replay-failure controls.

- Add exact core-SIMD source-pair checks and benchmarks for byte averages,
  high-byte extraction, and signed constant dot/sub expressions.

- Add semantic result-profile controls and loaded-artifact/omitted-case checks
  to the conformance test runner.

- Add shared/established compiler-path comparisons at admission boundaries,
  with typed-control validation, execution controls, and paired benchmarks.

- Add bounded rule-directed scalar, SWAR, and SIMD compiler checks, independent
  result models, activation controls, and equal-budget generation benchmarks.

- Add AMD64 loop-boundary regression checks for deferred producer placement,
  floating-point transport, register pressure, and zero-iteration traps.

- Add AMD64 fresh-worker comparisons for reused compiler scratch, error recovery,
  native execution, and worker memory release, with a test-only omitted-reset control.

- Add two prebuilt Grain standard-library assertion suites to the executable
  corpus, with matching guest sources, reproducible rebuild instructions,
  preserved licenses, and independently verified WASI execution oracles.

### Fixed

- Publish `wago build` output atomically, preserving existing artifacts when
  publication fails and respecting platform access controls and file metadata.
- Bound CLI module reads and artifact-cache admission, rejecting oversized
  inputs before cache lookup or allocation.
- Serialize plugin builds and configuration mutations, keep rejected staged
  rebuilds out of the active runtime, and cancel active Go commands during
  staged plugin changes. Bound verification and retry runners after publication.
- Read plugin metadata as one snapshot and isolate mutable plugin-set metadata.
- Make `wago add --allow-all` noninteractive, route plugin inspection aliases
  to the runtime, and group canonical plugin repository paths consistently.
- Keep version-cache cleanup within its intended tree, select stable semantic
  versions for official releases, and resolve annotated rolling-release tags.
- Reconnect refreshed installer shells to terminal input, await CLI runtime
  teardown, and preserve terminal close observers during shutdown.
- Reject stale local configuration saves instead of overwriting newer changes.
- Preserve guest roots and foreign-clone tokens during GC graph reconstruction;
  avoid retaining roots for immediately dropped extern-reference conversions.
- Preserve AMD64 pinned registers across `table.copy`, exclude fixed bulk
  scratch registers from immutable caches, and reload canonical ARM64
  `externref` destinations for `table.fill`.
- Correct deferred spill preservation, fixed-register conversion and comparison
  operands, `i16x8.bitmask` under register pressure, and memory32 wraparound in
  unrolled linear sums. Restore pinned locals across control and exception edges.
- Honor configured Core features in standalone compilation, reject invalid
  bounds-check modes and nil modules, decode block type indexes as signed
  33-bit values, and validate descriptor metadata and equality casts.
- Use structural identities for indirect-call types and sort provided imports
  by exact identity. Correct large ARM64 host-thunk transfers and wide
  synchronous host exchange areas.
- Correct worker scratch-growth coverage, bounds-test mode isolation, semantic
  mismatch counts, optional Node feature checks, and prepared-call benchmark setup.

- Match direct and validated feature summaries for bulk table instructions.

- Preserve live AMD64 values across signed i64 division when the overflow
  guard runs under register pressure.

- AMD64 guarded i64 constant stores use a single eight-byte native store.
  ARM64 additionally checks the entire access before writing, preventing
  partial memory updates from trapping unaligned constant stores.
- ARM64 table64 bulk operations now trap when `start + count` wraps instead of
  accepting the wrapped range and addressing outside the table allocation.
- Preserve live AMD64 collector references loaded by `global.get` across later
  allocations.
- AMD64 and ARM64 now report deferred division, remainder, and guard-page load
  traps before later conversion, memory, table, reference, and indirect-call traps.
- Preserve earlier call arguments when later deferred expressions use fixed
  registers for shifts or division, including mixed and tail calls.
- Local `wago-installer` builds no longer mistake a dirty tagged checkout for a
  published release on Go 1.24 through 1.26.
- Actions artifact downloads keep GitHub bearer tokens on the catalog origin
  instead of forwarding them to a cross-origin archive URL.
- Full uninstall removes a custom `WAGO_HOME` only when known Wago state cleanup
  leaves it empty, preserving unrelated files in a shared directory.
- Legacy exception-handling opcodes now report their unsupported encoding and
  a `try_table`/exnref migration hint instead of a generic invalid instruction.
- Recovered backend panics now return a distinct `InternalCompilerError` with
  function/bytecode context and bounded diagnostics instead of ordinary rejection.
- AMD64 and ARM64 preserve deferred division, remainder, and guard-page load
  traps before tail-call target checks or callee side effects.
- AMD64 guest floating-point execution now uses WebAssembly's nearest-even,
  masked-exception state and restores the host thread's MXCSR on every exit.
- AMD64 and ARM64 discard exited `try_table` handlers on taken branches, so
  later exceptions cannot jump into an exited scope or a returned frame.
- Preserve AMD64 `select` operands when deferred divisions, remainders, shifts,
  or rotates reclaim fixed registers, and report operand traps in WebAssembly
  evaluation order.
- Tables with no declared maximum can grow past 1,024 entries; a table can
  now at least double from its initial size.
- GC tables accept Core 3 initializers such as `(ref.null any)`, `ref.i31` and
  extended constants, and constant expressions accept chains of
  `any.convert_extern`/`extern.convert_any` on null. An allocating
  initializer is evaluated once, so every slot holds the same object.
- AMD64 nullability refinements preserve whether a reference belongs to the
  compact collector, so native function references are not scanned as GC roots.
- ARM64 scalar `min`/`max` local sinking now preserves an aliased right operand
  instead of overwriting it with the left operand before the comparison.
- Non-nullable bottom reference types such as `(ref noextern)` are accepted.
- `Global.GetValue`/`SetValue` work for `externref` globals holding converted
  GC references.
- AMD64 no longer crashes when a tail target throws after a wrapper-ABI tail
  call made inside a `try_table`, and accepts tail calls from register-ABI to
  result-bearing wrapper-ABI functions. ARM64 mixed register/wrapper tail
  loops no longer grow the stack.
- Managed code-generation plugins can no longer type-assert their restricted
  callback context to the full raw-encoder context on AMD64 or ARM64.
- A `try_table` may have up to 1,024 catch clauses (previously 8).
- ARM64 tail calls from a function with reference-typed parameters into a
  numeric register-ABI function no longer lose the callee's updates to
  register-pinned module globals.
- AMD64 tail calls from a function with reference-typed parameters into a
  function that is only called directly now pass the correct arguments and
  keep its updates to register-pinned module globals.
- Decode `0x64` consistently as the Core 3 non-null reference prefix, avoiding
  cross-vector consumption when it appears at the end of a value-type vector.
- AMD64 and ARM64 compile a `try_table` that has parameters in unreachable
  code instead of failing with an internal code-generation error.
- Darwin/ARM64 cancellation and `Close` no longer hang behind a concurrent
  garbage collection, and an interrupted call is no longer occasionally
  reported as successful.
- AMD64 no longer skips code after a `try_table` that is exited by a branch to
  its own end (for example `br 0`), which previously ran the exception handler
  instead and could return early or report an unhandled exception.
- Full-access AMD64 plugins can declare every optional CPU feature exposed by
  the encoder, and compiled artifacts preserve those admission requirements.
- Dropping a null `exnref` produced by the fallthrough of a `catch_ref` or
  `catch_all_ref` target no longer crashes the process on AMD64 or ARM64.
- A module declaring an unused exception tag with more than eight parameters is
  now rejected at compile time with a clear limit error instead of failing at
  instantiation.
- Exception records are sized per function: a function may nest up to 1,024
  `try_table` levels and hold up to 1,024 `catch_ref`/`catch_all_ref`
  results (previously 4 each, reserved in every function of a module with
  tags).
- Exception handler and rooted-catch indexes retain their full admitted range
  above 256 records on AMD64 and ARM64.
- Exception tags may carry up to eight values (previously two), including GC
  references such as structs, arrays, `i31ref`, `anyref` and `externref`.
- AMD64 `catch_all_ref` catches exceptions of every tag, not only the first
  declared one.
- `return_call_ref` works between any register- and wrapper-ABI signatures on
  AMD64. On ARM64, mixed tail loops through references no longer grow the
  stack, and a wrapper-ABI function's tail call into another instance no
  longer leaves that instance installed for its caller.
- Compiled artifacts record their native architecture and reject foreign-ISA
  code before allocating an executable image.
- Modules using `any.convert_extern`/`extern.convert_any` instantiate with any
  combination of reference tables.
- `ref.test` on an `anyref` converted from a host `externref` no longer traps
  at random on AMD64, and casts of such a value report a cast failure on
  ARM64.
- Global `ref.i31` initializers whose operand is extended-constant arithmetic,
  such as `(ref.i31 (i32.add (i32.const 1) (i32.const 2)))`, instantiate
  instead of failing as invalid compiled metadata.
- Custom plugin inputs can no longer be read through scalar or checked-memory
  accessors, which previously aliased them with spill slot zero.

## [v0.1.0-beta.11] - 2026-09-29

### Added

- Restore `WasmFunc.OpenSession` and `PreparedSession` for repeated calls under
  one instance reservation; `Close` releases the reservation.
- Add configurable export caching through `InvokeCacheSlots` and
  `WithInvokeCacheSlots`, with four inline slots by default and 1–255 entries.
- Add required WebAssembly 1.0 conformance checks and forced-SSE2 coverage.

### Changed

- Make SSE2 the AMD64 baseline with fallback lowering for core SIMD and
  supported relaxed SIMD; use newer CPU extensions when available.
- Speed ordinary and prepared invocations without requiring caller-owned
  sessions, and reduce ordinary Go host-callback overhead.
- Reduce quadratic work in recursive type analysis, compiler metadata,
  operand stacks, GC type mappings, and runtime lookups.
- **Breaking:** compiled artifacts use format v4. Recompile persisted artifacts
  from earlier releases before loading them.
- Make CI qualification profile-aware and remove duplicate corpus runs.

### Fixed

- Correct ARM64 overlapping call arguments, bulk-helper register clobbers,
  stale indexed addresses after signed loads, and wide fixed-array GC roots.
- Correct GC transient-root enumeration, reference-array initialization,
  promotion views, collection accounting, failed-restart recovery, and
  zero-value collector shutdown.
- Reject invalid GC headers, overlapping fields, invalid alignment, and
  incompatible inherited storage layouts.
- Validate malformed programmatic Wasm types, function bodies, instruction
  kinds, immutable-global writes, Memory64 offsets, and wrapped 32-bit indexes.
- Track CPU requirements for emitted plugin lowerings, so unused plugin imports
  no longer require AVX. Gate scalar bit-count instructions on CPU support.
- Correct canary artifact discovery and Windows publishing-cache setup.

## [v0.1.0-beta.10] - 2026-09-23

### Added

- The shared correctness and benchmark corpus now runs 40 full application
  executables end to end, with pinned provenance and exact independent output
  oracles for application-scale JavaScript, SQL, compression, CLI, compiler,
  language-runtime, cryptography, and FPGA-tool workloads.

### Changed

- Host imports instantiate faster and allocate less by sharing immutable
  dispatch thunks across instances and deferring instance-specific state until
  it is needed.
- Dynamic `memory.copy` and `memory.fill`, `memory.grow(0)`, and large funcref
  `table.fill` operations are faster across AMD64 and ARM64.
- Compiler value-type reuse, scalar host-call handling, wide GC dirty-range
  scanning, and Linux idle-memory reclamation reduce runtime and compilation
  overhead.

### Fixed

- Correct ARM64 miscompiles involving mixed float-call arguments, large `v128`
  stack displacements, pinned and deferred loads, `memory.fill` scratch
  registers, and guard-mode indexed-base reuse. These fixes address PDFium
  rendering failures and bulk-memory corruption under register pressure.
- Ensure reused linear memory is zeroed on Darwin when `MADV_ZERO` is
  unavailable.
- Initialize cached float constants only at function entry so branch-specific
  lowering cannot reuse an uninitialized register on AMD64 or ARM64.
- Correct nested shifts and rotates, non-null global writes, shared-memory
  imports, reference widening and nullability, multi-memory encoding, AVX-512
  high-register forms, large-offset bounds checks, GC maps and safepoints,
  passive-element overflow, and aliased code-buffer growth.
- Correct explicit Core-profile precedence, `_start` signature validation,
  watch-flag parsing, result formatting with mismatched metadata, plugin source
  selection, semantic-version wildcard validation, and full uninstall cleanup
  for active XDG directories and Fish completions.

## [v0.1.0-beta.9] - 2026-09-16

### Added

- `wago run` accepts repeated `--invoke` flags and calls the selected exports in
  order on one module instance. Each call consumes only the positional values
  required by its signature, including typed values such as `7:i64` and
  `3.5:f64`.
- Core 3 is enabled by default, including compact imports and broader
  WebAssembly GC validation and execution coverage.
- Portable typed host callbacks support ordinary scalar Go functions,
  `func(HostCall)`, and caller-aware `func(Caller, HostCall)` callbacks under
  both Go and TinyGo.

### Changed

- The README's one-shot Go installer command now runs the installer from
  `@main`, and the redundant persistent-installer example has been removed.
- **Breaking:** host imports now use `NewImports` and flat
  `HostFunc(module, name, fn)` registration. The namespace builder and the old
  `Func`, `CallerFunc`, raw-slot callback, and signature-specific registration
  APIs have been removed.
- **Breaking:** `WasmFunc` replaces `PrepareFunction` and all
  signature-specific prepared handles. `WasmFunc.Invoke(args...)` is the only
  resolved-function invocation method; numbered `Invoke0` through `Invoke4`
  methods have been removed.
- **Breaking:** public prepared sessions and `OpenSession` have been removed.
  Each invocation now performs its own lifecycle admission.
- **Breaking:** by-name execution is `Invoke` or `InvokeContext`; tagged-value
  calls use `InvokeValues` instead of `Call`.
- Host/Wasm dispatch, typed callbacks, Railshot-generated execution, branch
  hints, import-range lookup, and prepared-artifact admission are faster while
  retaining the existing ownership and resource checks.

### Fixed

- Preserve WebAssembly GC roots and metadata across fixed-array results,
  prepared calls, table reads, shared domains, cancellation, and callbacks.
- Bound synchronous host callback re-entry to four active calls per invocation
  chain, including cross-instance re-entry, without retaining an execution
  reservation between calls.
- Harden instance shutdown, cancelable admission, retained memory callbacks,
  compile-lifetime observers, prepared-artifact limits, and host re-entry close
  interruption.
- Correct Core 3 validation and name decoding, ARM64 register allocation and
  branch patching, Windows cleanup behavior, semantic-version prerelease
  ranges, build output aliasing, and installer fallback behavior.

## [v0.1.0-beta.8] - 2026-09-10

### Added

- Added Beta and commit-addressed Canary release channels, with qualified
  release artifacts and a Go-native installation route.
- Added explicit native-artifact trust controls, runtime resource policies,
  callback re-entry, and broader Core 3 and WebAssembly GC support.
- Added end-to-end semantic corpus coverage and differential engine-state
  testing.

### Changed

- Replaced the Make-based developer interface with Just.
- Reduced compiler memory use, compile latency, host-call overhead, and prepared
  invocation latency across AMD64 and ARM64.
- Simplified release notes and installer/channel discovery behavior.

### Fixed

- Fixed JIT, invocation, validation, settings, TinyGo trampoline, signal,
  reference-lifetime, and resource-limit correctness issues found by the
  September audit.
- Fixed AMD64 corpus miscompiles, ARM64 indexed bulk-memory bounds checks, and
  incomplete typed-select immediate decoding.
- Fixed Beta discovery and retracted legacy tagged Canary module versions.

[Unreleased]: https://github.com/wago-org/wago/compare/v0.1.0-beta.20...HEAD
[v0.1.0-beta.20]: https://github.com/wago-org/wago/compare/v0.1.0-beta.19...v0.1.0-beta.20
[v0.1.0-beta.19]: https://github.com/wago-org/wago/compare/v0.1.0-beta.18...v0.1.0-beta.19
[v0.1.0-beta.18]: https://github.com/wago-org/wago/compare/v0.1.0-beta.17...v0.1.0-beta.18
[v0.1.0-beta.17]: https://github.com/wago-org/wago/compare/v0.1.0-beta.16...v0.1.0-beta.17
[v0.1.0-beta.16]: https://github.com/wago-org/wago/compare/ccc1e1cacf9e45f1f8cb75198e7e1a488396ad81...v0.1.0-beta.16
[v0.1.0-beta.15]: https://github.com/wago-org/wago/compare/v0.1.0-beta.14...v0.1.0-beta.15
[v0.1.0-beta.14]: https://github.com/wago-org/wago/compare/v0.1.0-beta.13...v0.1.0-beta.14
[v0.1.0-beta.13]: https://github.com/wago-org/wago/compare/v0.1.0-beta.12...v0.1.0-beta.13
[v0.1.0-beta.12]: https://github.com/wago-org/wago/compare/v0.1.0-beta.11...v0.1.0-beta.12
[v0.1.0-beta.11]: https://github.com/wago-org/wago/compare/v0.1.0-beta.10...v0.1.0-beta.11
[v0.1.0-beta.10]: https://github.com/wago-org/wago/compare/v0.1.0-beta.9...v0.1.0-beta.10
[v0.1.0-beta.9]: https://github.com/wago-org/wago/compare/v0.1.0-beta.8...v0.1.0-beta.9
[v0.1.0-beta.8]: https://github.com/wago-org/wago/releases/tag/v0.1.0-beta.8
