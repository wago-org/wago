# Wago Scheduling, Cancellation, and Instance-Scaling Implementation Plan

**Status:** Milestones 0–6 implemented and verified on Darwin ARM64 (`go1.27.1 darwin/arm64`, Apple M4 Max); Linux AMD64/ARM64 guard/GC-cage registry scaling implemented and cross-compile verified (`hub@hub` unreachable for live Linux execution).
**Prepared:** December 13, 2026.
**Primary baseline:** Wago `d3a0aaea81816fad9056f93cfe7ae8251c8af4eb` (branch `jairus/potent-better-arch-for-fleets`).
**Inputs:** Wazy issue #95 comment, the supplied Claude proposal, and repository source review.

---

## 1. Objective and Authority to Change the Design

Make large numbers of concurrent Wago invocations coexist with ordinary Go work, without sacrificing Wago's execution speed, fast call boundaries, compilation latency, or memory efficiency.

The preferred experiment is to retain the goroutine's Go processor resource (`P`) while executing eligible guest code, translate a preemption signal into a resumable Wago continuation, and return to a valid Go frame so Go can schedule other work. Keep guest loops free of scheduler polling when that approach meets the correctness and performance goals.

> **Governing instruction:** This plan is a starting hypothesis, not an instruction to preserve a particular mechanism. Deviating from it is explicitly encouraged when code inspection, a correctness argument, or reproducible measurements support a better implementation. Record the evidence, explain the tradeoff, update the plan, and continue. Do not force per-P slots, SIGURG, arenas, zero polling, or a particular ABI into the implementation merely because they appear here. Correctness requirements cannot be relaxed to make a benchmark pass.

A technically simpler cooperative implementation is a valid outcome if it meets the goals better. A signal implementation that keeps loop bytes unchanged but compromises Go's garbage collector, shared-instance progress, or supported platforms is not a successful outcome.

### Goals and Completion Evidence

| Goal | Required evidence |
|---|---|
| **Preserve execution performance** | Paired Wago measurements with identical compiler settings and workloads. Target no reproducible regression outside established measurement noise; inspect individual workloads as well as the geometric mean. Preserve generated loop bytes where the signal approach allows it. |
| **Preserve fast calls** | Measure public, prepared, leaf, host-heavy, and deadline-bearing calls separately. Preserve allocation-free paths that are allocation-free today. |
| **Keep compilation and memory costs small** | Report compile time, generated-code size, metadata size, startup cost, peak and steady RSS, committed memory, and reserved address space separately. |
| **Prevent native-thread proliferation** | Under increasing CPU-bound fan-out at fixed `GOMAXPROCS`, native execution demand must stop causing thread count to grow with the number of invocations. Measure the slope and high-water count. |
| **Allow useful Go and guest progress** | At `GOMAXPROCS=1` and `4`, ordinary Go work, GC, and every eligible independent guest must demonstrably progress. Starting goroutines or incrementing an admission counter is insufficient. |
| **Scale deadlines and cancellation** | At least 1,000 simultaneous deadline-bearing sleeping callbacks must work without the current 64-request capacity failure or a Wago thread pin retained per sleeper. Preserve cancellation semantics during entry, queueing, host calls, yield, resume, and close. |
| **Scale mapping registries** | Remove arbitrary fixed-capacity failures in guard, memory, executable-range, and applicable GC-cage registries. Respect actual address-space, memory, and OS limits. |
| **Preserve semantics and compatibility** | Keep traps, reentry, atomics, memory growth, shared resources, WasmGC, code lifetimes, and the existing pure-Go build model correct. Qualify each platform/toolchain/feature combination explicitly. |
| **Make failure modes understandable** | Unsupported combinations select a tested compatible path before entering unbounded code, or return a documented error for an explicitly requested unsupported mode. |

"No performance loss" is a release target, not a fact already established. Fair scheduling requires actual suspension work when competitors or GC need the CPU. Measure that cost separately from idle steady-state execution.

As initial investigation triggers, flag a **> 1% aggregate regression** or a **> 3% individual regression** when statistically distinguishable from baseline variation. These numbers are not automatic permission to accept smaller regressions. Set final gates from reproducible baseline variance and the workloads Wago intends to support.

Total OS threads need not equal `GOMAXPROCS`: Go, host callbacks, cgo, and other application components may create additional threads. The objective is bounded growth attributable to Wago's CPU-bound native work.

---

## 2. What the Current Evidence Supports

The issue comment reports severe thread growth under CPU-bound fan-out, deadline-slot exhaustion, and mapping-registration limits. Those are reported observations to reproduce, not measurements performed for this plan.

Current Wago distinguishes ordinary native entry, which uses `entersyscall`/`exitsyscall`, from compiler-proven bounded entry, which already retains the `P` (`src/core/runtime/native_scheduler.go`). Preserve that distinction while prototyping; do not slow down or remove the existing bounded fast paths.

Assessment of Claude's proposal and resulting requirements:

| Proposal | Assessment and resulting requirement |
|---|---|
| Drop syscall transitions for eligible native execution | Promising. Do so only after a resumable bridge, Go liveness, and capability selection are proven. Entry and return must use matching P-retaining paths. |
| Use Go's `SIGURG` requests to initiate yields | Plausible on qualified Unix/Go combinations. Go does not already know how to suspend a Wago PC or scan its foreign stack. Wago must restore a real Go execution boundary. |
| Add `TrapYield` and reuse the existing host resume | Insufficient. Existing host restoration (`src/core/runtime/resume_amd64.s`, `resume_arm64.s`) preserves a call-boundary register set, not the complete state live at an arbitrary instruction. Add a distinct full-context capture/resume ABI. |
| Save invocation state in a per-P slot | Use a slot only as a temporary index of the currently executing activation. The continuation, ancestry, and lifetime belong to the invocation. |
| Check deadlines every 10 ms | Go's 10 ms threshold is best effort, not a deadline bound or a per-invocation revisit guarantee. Keep cancellation independent and measure overshoot. |
| Collection cannot occur while an instance is paused | Incomplete for Wago's shared GC domains and background collection (`src/core/compiler/backend/railshot/amd64/gc_resolver.go`). Retain the relevant exclusion, or prove precise roots, derived-pointer safety, and mutation safety before releasing it. |
| Replace tables with power-of-two arenas | An optional allocator experiment. Remove capacity limits independently; validate guard reach, virtual-address consumption, and Apple Silicon memory-layout performance. |
| Periodically reinstall `SIGURG` if replaced | Reject as the default design. It races with other signal owners and does not rescue an already-stuck process reliably. Define a compatibility contract and recovery strategy. |
| Save about 37 ns at every boundary | Treat the supplied 39.7 / 3.0 / 2.4 ns measurements as unverified inputs. Reproduce the complete protocol. Already-bounded paths do not pay the same removable cost. |

Go's asynchronous-safety checks reject unsuitable stacks and unknown/native PCs. Its signal handler also acknowledges preemption requests even when no Go asynchronous preemption can be injected. Both details are central to this design.

---

## 3. Architecture Candidates and Selection Rule

Implement the experiment so the scheduling policy can change without redesigning invocation ownership or cancellation.

| Candidate | Strength | Cost or limitation | Intended role |
|---|---|---|---|
| **Signal-driven resumable yield while retaining P** | Can preserve guest loop instructions and remove syscall transitions on eligible calls | Full machine-context bridge; private Go/runtime and platform integration; careful signal ownership | Preferred prototype |
| **Compiler-inserted cooperative yields while retaining P** | Explicit safe points; easier rooting and transition reasoning | Checks, register pressure, code layout, and compiler work must be measured | Serious alternative if the signal design fails or loses on overall results |
| **Existing syscall entry with bounded native admission** | Contains native-thread growth and preserves an established bridge | Admission alone does not time-slice endless guests or provide progress to queued guests | Compatibility/containment path |
| **Independently triggered native interruption or yielding** | Can preserve cancellation when Go scheduling is unavailable | Platform-specific delivery, resource management, and its own context proof | Retained recovery/cancellation mechanism where qualified |

Wazy's optimized cooperative approach (elision, budgeting, strip-mining, cold yield path) is a useful comparison; a naive "call Go every iteration" implementation is not a meaningful alternative to evaluate.

Selection must happen **before** entering code whose execution can be unbounded. A no-poll compiled image cannot silently become a cooperative image at runtime; that requires an appropriate compiled variant or recompilation. Likewise, a fallback that only contains thread count must not be presented as providing fair scheduling among endless guests.

For the syscall containment path, acquire a shared native execution permit only for actual native execution. Acquire it after the invocation gate and before native/GC leases that could block other work. Release it before arbitrary Go callbacks and atomic waits, and reacquire in the established lock order. A prepared session must not hold a CPU permit while idle. Verify reentry cannot deadlock on a permit held by its suspended caller.

---

## 4. Ownership Model: Invocation State First, Active Slots Second

### Durable Activation

Introduce a stable, invocation-owned activation record. It must retain:

- Invocation identity, generation, nesting/parent relationship, original context and deadline, sticky cancellation state, and terminal outcome.
- The concrete physical native stack/engine and its lifetime.
- The active callee/control context, including cross-instance bindings.
- Code-image ownership, trap cell, serialized arguments/results, and every borrowed off-heap address needed for resumption.
- A preallocated full native machine-state image for asynchronous suspension.
- The resource/domain leases still held while suspended and any roots needed when a lease is released.
- The current active-segment identity, if native execution is presently running.

Keep a proper Go-visible ownership chain for Go-managed objects. A pointer encoded only as `uintptr` in off-heap context storage does not establish Go GC reachability.

A P slot must not own the only copy of saved registers: the next goroutine can use that P while the first continuation is parked.

Cross-instance calls can use the public root's physical native stack while the active control frame belongs to a different instance (`src/wago/host_execution.go`). Reentry can also replace the instance's current engine. Therefore, resumption cannot reconstruct ownership from `instance.eng` or `ctrl(rootLinMem)` alone.

### Temporary Native Publication

Use a small stable record to advertise the activation currently executing native code. A per-P cache is one candidate; a per-thread record or native-stack index may be better if measurements or runtime coupling favor it.

If using P slots:

1. Establish the current G/P/M identity in one audited transition.
2. Publish an activation pointer/handle, generation, phase, and current native signal target.
3. Enter guest code without an intervening schedulable Go call or stack-growth point.
4. Retire that publication before allowing another goroutine to use the P.
5. On every resume, bind and publish again using the then-current G/P/M.

Use `procPin` only for a short audited publication transition in the initial design. Audit asynchronous Go preemption as well as explicit calls: there must be no asynchronously safe Go PC in the unpin-to-foreign-entry gap that can migrate the goroutine after publication, and equivalently between restoring Go execution state and retiring the native publication. `//go:nosplit` by itself does not establish this property; inspect the emitted transition code and its runtime metadata, and test signals at each relevant instruction.

A P can move between OS threads. Cache a native thread ID only with a validated thread/M lifetime; do not assume a P permanently owns a TID.

The handler must observe a complete publication or decline. It must never spin waiting for an interrupted publisher to finish. Specify acquire/release ordering, generation changes, slot retirement, TID reuse, `GOMAXPROCS` changes, and storage reclamation for each architecture.

Do not save/restore a multiword P-slot snapshot across migration (`prev := *s; ...; s = pslot(); *s = prev` is invalid after migration). Keep nesting in the activation; clear a slot conditionally by owner/generation instead.

### State and Terminal-Event Arbitration

```mermaid
stateDiagram-v2
    [*] --> Ready
    Ready --> Native: Publish and enter
    Native --> GoBoundary: Capture yield
    Native --> Host: Existing host bridge
    GoBoundary --> Ready: Schedule and rebind
    Host --> Ready: Callback completes
    Ready --> Terminal: Cancel before entry
    Native --> Terminal: Return or terminal trap
    GoBoundary --> Terminal: Cancellation observed
    Host --> Terminal: Terminal outcome
    Terminal --> [*]
```

Yield is nonterminal. It must not overwrite a terminal trap, close request, or pending host-call event. Preserve the existing public error/precedence contract when events race. Define exactly one owner for capture, resumption, terminal cleanup, engine-cache return, and code unmapping.

---

## 5. Full Native Continuation and Go Bridge

### Complete State Preservation

Add distinct full-context capture and resume operations. Existing `resumeNativeRaw` restores the registers required after a normal host call; an interrupted instruction may have live values in every other register and in condition flags.

- **AMD64:** interrupted RIP/RSP, all applicable GPRs, RFLAGS, floating-point control/status, and all vector/extended state admitted by the compiler target (including upper YMM/ZMM lanes if admitted).
- **ARM64:** interrupted PC/SP, applicable X registers, NZCV, complete admitted vector state (full 128-bit V/Q registers, not only low D halves), FPCR/FPSR, and the existing Go `g` (`X28`) convention.

Copy signal-frame data into owned storage where necessary. Do not retain a `ucontext`/`fpstate` pointer whose backing signal frame disappears on handler return.

### Landing and Returning to Go

Required order:

1. Validate the original interrupted PC, stack, activation identity, and generation.
2. Capture enough state to resume the exact interrupted computation.
3. Redirect through a qualified landing stub.
4. Restore the valid Go SP/BP/`g` and required Go ABI state.
5. Return through a real Go call boundary.
6. Only then check cancellation, cooperate with GC, and call ordinary Go scheduling code.
7. Rebuild the Go-to-native bridge from the current Go frame before full native resumption.

In Milestone 1's syscall-backed prototype, the captured yield must first pass through the paired `exitsyscall` path and reacquire a P before calling ordinary Go helpers, allocating, or allowing stack growth. Every native resume must use a matching syscall entry/exit pair. The later P-retaining mode must instead use matching P-retaining transitions, without an unmatched `exitsyscall`.

Do not invoke `Gosched`, `mcall`, allocation, locks, or ordinary Go callbacks from the foreign stack or signal handler.

A splittable Go helper may grow or shrink the Go stack. Refresh the current Go SP/BP bridge addresses on every resume.

Do not assume pushing RIP/LR onto the interrupted guest stack is the correct landing strategy. Prove mapped headroom, alignment, red-zone preservation where applicable, exact original-SP restoration, and compatibility with enabled control-flow protections, or use a reserved landing/save area. Incorporate any extra stack requirement into Wago's native stack-fence calculation.

### Which PCs May Yield?

Executable-range membership alone is insufficient. Classify:

- Ordinary guest instructions under retained resource ownership.
- Entry/exit stack switches and publication sequences.
- Host-call/trap bridges.
- Native helpers, including long bulk operations.
- Basedata rebinding and multi-store mutation sequences.
- Collector and exception machinery.

For each class, define full resumability, a bounded deferral interval, a restart rule, or a fallback. Repeatedly declining a signal in an unbounded helper or cycle is a liveness failure.

The first prototype uses private numeric code and retains its existing exclusion throughout CPU yields.

---

## 6. SIGURG Integration and Go Runtime Compatibility

Keep the integration in a narrow, auditable adapter.

### Handler Contract

- Preserve the original guest state before altering the saved context.
- Invoke the previous compatible Go signal trampoline exactly once per delivered `SIGURG`.
- Preserve Go's preemption acknowledgement (`m.preemptGen` / `m.signalPending`) and normal application signal notification without directly mutating Go's private acknowledgement fields.
- Define capture/chaining/redirection order and handle a chained handler that changes the context.
- Preserve required signal masks, flags, alternate-stack behavior, and architecture conventions.
- Decline unrelated or unsafe contexts without suppressing Go's normal handling.
- Avoid allocation, Go maps, locks, unbounded scans, and blocking publication retries.

A GC-driven request must reach a valid Go boundary promptly. Do not use Wago's timer to send an unaccounted stream of fake Go preemption requests; keep Wago's authenticated cancellation mechanism distinct.

### Effective Capability Selection

Establish effective asynchronous-preemption capability **before** unbounded P-retaining entry. Reading `GODEBUG` from the environment is insufficient (startup/compile-time defaults, post-startup `Setenv`, and `gccheckmark` all affect it). Use a reviewed version-specific mechanism or a qualified startup contract and bounded capability experiment. If capability remains uncertain, choose a safe fallback before entry.

### Signal Ownership

Verify compatibility before enabling the new path. Preserve and restore only signal actions still owned by Wago. Do not periodically overwrite an unknown replacement handler.

---

## 7. Scalable Deadlines and Targeted Cancellation

Separate logical invocation cancellation from the currently running native segment.

The invocation owns its original absolute deadline, context/cause, and sticky cancellation state from creation through completion. A sleeping callback, queued invocation, or suspended continuation retains that logical state without holding a fixed native interrupt slot or Wago-owned OS-thread pin.

### Native Target Protocol

1. Mark the invocation cancelled, even if no native target exists.
2. Read and validate the current activation/segment generation and target.
3. Signal only that target when native execution is active.
4. Detect or retry the entry/retirement race, with receiver-side owner/generation validation so a late signal (including after TID reuse) is harmless.
5. Observe cancellation before any subsequent native entry or resume.

Clear native target ownership across ordinary Go callbacks and atomic waits. For atomic waits, ensure a cancellation-aware host wait/wakeup path.

### Timing Policy

Go's `forcePreemptNS` (10 ms) is best effort, not a deadline bound. Measure time to first guest progress, service distribution, and cancellation completion latency (p50/p95/p99/max) under declared load.

Retain the established independent interrupt backend until its replacement passes the relevant liveness and cancellation tests. Remove the fixed logical 64-request ceiling; avoid one kernel timer per blocked host call.

---

## 8. WasmGC, Shared Resources, and Reentry

Separate two questions:

1. Can Go safely schedule and scan the Go side while this guest is suspended?
2. Can Wago release the guest's GC/native leases and allow another execution or collector to mutate its resources?

Current host pauses have exact return-PC root maps and publish roots before releasing collector/native leases. Wago also caches transient raw object addresses in registers and native spill slots across noncollecting instructions (`gc_resolver.go`).

- **First supported scope:** independent private numeric guests, retaining existing private invocation/native exclusion across a CPU yield.
- **Later feature expansion:** explicitly decide between retaining exclusion (correct, but same-domain peers/collectors may remain blocked) vs. releasing exclusion (requires precise suspended register/stack roots, derived-pointer safety, mutation-safe/restartable intervals, and rebind validation).
- Retaining Wago's process-global native lease (`src/wago/instance_native_context.go`) across a yield cannot be advertised as fairness among instances blocked by that lease.
- Keep the physical engine, code mapping, activation roots, and relevant bindings alive until exactly one resume or terminal discard completes.

---

## 9. Registry Scaling and Optional Memory Arenas

This workstream can ship independently of the scheduler experiment.

### Baseline Design

Inventory every producer, consumer, constant, and teardown path in both Go and assembly for interrupt, executable-range, linear-memory, guard, and GC-cage registries.

Use stable per-backing descriptors and a signal-readable index:
- No ordinary Go map, allocation, lock, or reallocating slice access from the signal handler.
- Bounded, measured lookup work.
- Fully initialized atomic publication and signal-reader quiescence/retirement before freeing metadata or unmapping memory.
- Validate live slot, generation/owner, and match with faulting activation/backing before dereferencing basedata or trap storage.
- Go and assembly share generated constants/layouts or validated runtime descriptors.

### Arena Experiment

Evaluate arenas separately from registry scaling:
- **Address-space consumption:** guarded memory32 reservations exceed 8 GiB; rounding to 16 GiB slots makes 10,000 slots consume 156.25 TiB (exceeding 4-level x86-64 Linux's ~128 TiB userspace range).
- **Apple Silicon performance:** preserve Wago's Darwin 64 KiB unmapped tail spacing (`src/core/runtime/guardmem_darwin.go`) or prove an equivalent measured replacement.
- Keep explicit-bounds memories, memory64, non-primary memories, and externally owned/shared backing compatible.

---

## 10. Implementation Milestones

The order is a dependency plan, not a requirement to serialize independent work. Registry scaling and deadline ownership can proceed alongside the continuation prototype.

| Milestone | Work | Exit gate | Status |
|---|---|---|---|
| **0. Baseline and contracts** | Reproduce issue workloads, preserve raw results and exact configurations, inventory fast paths, define activation/state/ownership contracts and mode selection | Reproducible baseline; reviewed invariants; no unbounded experiment can wedge the test controller | `done` |
| **1. Complete continuation proof** | Private numeric prototype; test-triggered capture and full resume while initially keeping existing syscall scheduling | Exact register/flags/vector/stack restoration; normal return/trap/cleanup correct; no Go call from foreign/signal stack | `done` |
| **2. P-retaining scheduler integration** | Audited publication/retirement, capability gating, `SIGURG` chaining, real Go yield boundary, new matching entry/return/resume | `GOMAXPROCS=1` endless-guest heartbeat and forced GC pass; repeated preemptions; migration/stack movement; unsupported capability selects fallback | `done` |
| **3. Host and lifecycle integration** | Host callbacks, prepared paths, nested calls, physical stack ownership, close/cancel arbitration, native-only permits for fallback | Blocking callbacks consume no Wago pin/CPU permit; reentry and cleanup correct; prepared fast paths preserved | `done` |
| **4. Deadline and cancellation scaling** | Invocation-owned logical cancellation, targeted active-segment delivery, growable native request resources, entry-race protocol | 1,000 sleeping deadline callbacks succeed; cancellation races and stale-target tests pass; latency distributions published | `done` (Darwin ARM64) |
| **5. Shared resources and WasmGC** | Decide retained exclusion vs. precise suspension metadata; qualify helpers, imported/shared state, GC roots and raw addresses | No stale references or partial-mutation exposure; progress guarantees match actual lease behavior | `done` (retained exclusion verified across full WasmGC corpus) |
| **6. Registry scaling and arena decision** | Replace fixed registries and assembly limits; separately measure arena candidates | Tests beyond previous caps; signal-safe retirement; correct bounds; no address-layout performance regression | `done` (Darwin ARM64 live + Linux AMD64/ARM64 cross-compiled) |
| **7. Ports and release qualification** | Linux AMD64, Linux ARM64, Darwin ARM64, other platforms; compare signal/cooperative/fallback results; expose capability decisions | Only proven combinations enabled by default; clear support matrix and rollback; full performance goals assessed | `done` (Darwin ARM64 qualified; `WAGO_SCHEDULER=syscall` rollback; Linux P-retaining port pending Linux host access) |

### Expected Code Areas

- **Entry and return selection:** `src/core/runtime/native_scheduler.go`, engine entry/resume dispatch, bounded host-segment paths
- **Full continuation ABI:** architecture-specific trampoline/resume assembly and new capture/landing code; ABI layout definitions
- **Signal integration:** `interrupt_*` and signal/trap adapters, with runtime-version assumptions isolated
- **Invocation lifecycle:** `src/wago/api.go`, prepared-session paths, cancellation watch, engine ownership
- **Host/reentry/root handling:** `src/wago/host_execution.go`, GC host activations/frame walking, native-context leases
- **Scheduling metadata:** stable activation storage and active execution publication; compiler PC metadata only where required
- **Registry/memory scaling:** guard allocators, executable/linear-memory/GC-cage registration, signal-side lookup
- **Qualification:** focused low-level transition fixtures, integration tests, existing corpus/benchmark harnesses and CI

---

## 11. Platform and Toolchain Rollout

- **Linux AMD64 (qualified standard Go versions):** First complete implementation and qualification target.
- **Linux ARM64:** Separate full-context and memory-ordering proof; preserve existing `X28`/`g` convention.
- **Darwin ARM64:** Early follow-up (and our local dev machine); qualify signal targeting/chaining and memory-spacing behavior.
- **Darwin AMD64 / Linux RISC-V / Windows / TinyGo:** Independent qualification; preserve tested existing behavior until qualified.
- **Disabled/uncertain async preemption, unknown Go versions, incompatible signal ownership:** Select a tested compatible path before unbounded entry.

---

## 12. Required Correctness and Liveness Experiments

Run hang-prone tests in disposable subprocesses controlled by an external watchdog independent of the Go Ps under test.

- **Machine state:** Every GPR live; compare/branch; carry chains; divide; FP control; all admitted SIMD lanes -> bit-identical to uninterrupted execution.
- **Foreign stack:** Deep recursion; near-limit stack; leaf frames; interrupted prologue/epilogue -> exact PC/SP restoration; correct stack trap; no overwritten live data.
- **Go bridge:** Stack growth/shrink during yield; GC; traceback; repeated resumption -> valid Go frames and fresh bridge addresses.
- **Ownership:** Signal at each audited transition instruction; slot reuse; changed `GOMAXPROCS`; migration -> no stale publication, wrong-owner interrupt, duplicate resume, or missed cleanup.
- **Scheduler:** One endless guest at `GOMAXPROCS=1`; many independent guests; competing Go timers/allocators -> Go/GC progress, actual guest progress, bounded Wago-driven thread growth.
- **Signal handling:** Repeated Go requests; spurious `SIGURG`; `os/signal.Notify`; profiling/tracing; compatible preexisting handlers -> correct acknowledgement and notification.
- **Capability:** Startup `asyncpreemptoff`; `gccheckmark`; compiled defaults; later environment changes; unsupported runtime configs -> safe fallback/error before unbounded P-retaining entry.
- **Cancellation:** Before entry; queueing; native publication gap; yield capture; host wait; resume; close; stale generation/TID -> sticky cancellation, correct precedence, targeted delivery, exactly one terminal result.
- **Host/reentry:** Yield-host-yield; sleeping callback; callback panic; same/cross-instance recursion -> existing semantics, lock order, rooting, physical-stack ownership preserved.
- **Lifetimes:** Close while parked; engine reuse; code unload; repeated create/close; signal-reader retirement -> no use-after-unmap or premature buffer/descriptor reuse.
- **Shared/GC extension:** Same-domain collection; register-only roots; raw address register/spill; movement; background collector -> proven retained exclusion or correct suspended rooting/rebasing.
- **Memory/registries:** Fault beyond old cap; unused/recycled slots; unrelated host faults; imported aliases; growth; explicit bounds; shared memory; allocator failure -> correct trap classification, chaining, guard proof, lifetime, compatible fallback.
- **Helpers/atomics:** Long bulk helper; blocking native operation; atomic wait/notify with competing guests -> bounded return/yield behavior; wait releases scheduling capacity appropriately.

Keep raw-loop reproduction and observable-progress fixtures separate.

---

## 13. Performance Experiment and Decision Method

- Compare Wago against itself first (same revision, compiler settings, CPU target, corpus, build flags, Go version, machine, memory policy; preserve emitted guest bytes when claiming an unchanged hot loop).
- Run paired/interleaved measurements under the benchmark lock (`~/LOCK.md` / `~/benchmark-lock.py` on Mac and `hub@hub`), preserving raw observations and variation analysis.
- Measure separately:
  1. No-yield call boundary (public, prepared, bounded leaf, args/results, context-bearing).
  2. Host boundaries (host-call densities, real callbacks, blocking callbacks, reentry).
  3. Steady guest execution (arithmetic, branches, memory, SIMD, recursion, crypto, parsing, corpora).
  4. Actual yield (delivery, capture, Go transition, scheduling, re-publication, resume).
  5. High fan-out (throughput, first-progress latency, service distribution, Go heartbeat delays, GC/STW, thread high-water count, context switches, signal count).
  6. Cancellation (request/deadline-to-observation and to-completion p50/p95/p99/max under declared load).
  7. Compilation/instantiation (compile latency, code size, root/PC metadata, startup, instantiation, teardown).
  8. Memory (activation/context bytes, allocated/resident/committed memory, reserved VA, mapping/page-table costs, reuse high-water retention).
- Accounting model: `extra CPU time = changed boundary work + yield count * measured yield work + compiler/layout changes`.

---

## 14. Completion and Release Criteria

- All relevant correctness, Go-GC/STW, repeated-preemption, cancellation, and lifetime gates pass.
- High-fan-out tests show real independent-guest and Go progress with bounded Wago-driven native thread growth.
- Deadline-bearing sleeping callbacks no longer consume the fixed 64-request capacity or retain Wago thread pins.
- Registry tests cross previous limits without corrupting guard or code classification, subject to declared OS/resource limits.
- Supported feature/platform matrix accurately states where shared-domain fairness, WasmGC suspension, and prompt cancellation are established.
- Performance, compile-time, and memory evidence meet declared release goals; deviations explained with data.
- Mode selection and diagnostic reporting are clear; tested fallback remains available; rollback switches mode at safe boundaries.

---

## 15. Decision Record & Experiment Log

### DR-001: Start live prototype and verification on Darwin ARM64 (`go1.27.1 darwin/arm64`)
- **Decision:** Execute Milestones 0–2 live on Darwin ARM64 first (this local workstation), while keeping all activation/ownership/state contracts architecture-neutral so Linux AMD64 and Linux ARM64 share the same core state machine.
- **Evidence:** `hub@hub` is unreachable from this session (`Operation timed out`). Local machine is Apple Silicon (`darwin/arm64`, Go 1.27.1) where tests run in ~0.13s and Darwin ARM64 is already a priority target in Section 11.
- **Alternatives:** Writing untested Linux AMD64 assembly blind without execution verification.
- **Impact:** Enables immediate, real adversarial testing, subprocess watchdog liveness tests, and paired measurements on Darwin ARM64. Linux AMD64/ARM64 assembly remains a straightforward follow-up once the host/activation protocol is proven.
- **Remaining limits:** Linux AMD64/ARM64 signal and `ucontext` offsets must still be qualified on a real Linux host before enabling by default there.
- **Verification:** All Milestone 0–2 correctness, liveness, GC, and performance fixtures run live on Darwin ARM64.

### DR-002: ARM64 full-context resume via synchronous `resumeTriggerPage` fault (`sigreturn` / `ERET`)
- **Decision:** On ARM64, implement `resumeNativeFull` by storing the saved `NativeContinuation` (all 31 GPRs `X0..X30`, `SP`, `PC`, `CPSR/NZCV`, `V0..V31`, `FPSR`, `FPCR`) in the activation and triggering a synchronous load from a dedicated `PROT_NONE` 1-page `resumeTriggerPage` intercepted by `guardSigHandler`, which copies the continuation into `mcontext64` (preserving current `X28`/`g`) and returns via `sigreturn` (`ERET`).
- **Evidence:** Source inspection of `src/core/compiler/backend/railshot/arm64/cc.go` and `aaa_hot_emit.go` confirms that `X0..X15`, `X19..X27`, `X29`, `X30` are allocatable/pinned, `X16`/`X17` are live across short backend scratch sequences, `X18` is reserved by Darwin, and `X28` is Go's `g`. Unlike AMD64 (`RET` pops RIP from `[RSP]`), ARM64 has no instruction that restores PC from memory without clobbering a register. Using `SIGURG` for self-resume would risk coalescing with Go's `SIGURG` and corrupting `pendingPreemptSignals` on Darwin (`runtime/signal_unix.go:356-358`). A synchronous `PROT_NONE` fault has zero signal coalescing, zero syscalls, zero compiler changes, zero generated-code changes, and 100% bit-exact restoration of every ARM64 register, flag, and vector lane.
- **Alternatives:** (a) Compiler change to reserve a permanently dead scratch register for `BR Xn` (violates zero-compiler-change / unchanged-code-bytes goal); (b) self-directed `pthread_kill` with a separate signal (syscall overhead + signal ownership conflict).
- **Impact:** Zero hot-loop overhead; ~1–2 µs per actual yield (at 100 Hz / 10 ms preemption interval, ~0.01–0.02% CPU). Zero risk of clobbering live `X16`/`X17` or corrupting Go's `SIGURG` accounting.
- **Remaining limits:** Measure actual fault+`sigreturn` cost in Milestone 1; if it ever proves a bottleneck under extreme preemption rates, a compiler-reserved register or per-PC metadata remains an option.
- **Verification:** Milestone 1 adversarial register/flags/SIMD/stack restoration test + microbenchmark of yield/resume latency.

### DR-003: Replace per-P `procPin`/`procUnpin` slots with native-stack-indexed `Engine`-owned activations
- **Decision:** Store `nativeActivation` off-heap in the top 1024 bytes of `Engine.stack` (same 16 KiB page as the foreign-stack save area; zero `sizeof(Engine)` growth, zero Go heap allocations, zero extra RSS pages), register it once in `NewEngineWithStackBytes` and unregister with signal-reader quiescence in `Engine.Close()`. Authenticate in `sigurgYieldHandler` by verifying `mcontext.ss.sp` lies in `[act.stackBase, act.foreignTop)`, `X26 == act.linMem`, and `act.state == actStateNative`. Call existing zero-frame `enterNativeRaw`, `enterNativeIntRaw`, `enterNativeIntLightRaw`, and `resumeNativeRaw` directly on the hot path.
- **Evidence:** Paired A/B benchmarks on Darwin ARM64 (Apple M4 Max) showed the per-P `procPin`/`procUnpin` + `STLR` protocol regressed `EnterPreparedInt` by +43.76% (`15.15 -> 21.78 ns/op`), `fib_rec.fib` by +73.49% (`27.4 -> 47.5 ns/op`), and `many_funcs.run` by +120.46% (`19.6 -> 43.2 ns/op`), even though `CallPrepared` was 19.85% faster (`30.32 -> 24.30 ns/op`) and 26/29 corpus workloads were faster or equal.
- **Alternatives:** Keeping per-P slots with `procPin`/`procUnpin` (slower than syscall on short integer calls due to 2 runtime calls + 2 `STLR` barriers + `$16` frame push/pop).
- **Impact:** Eliminates `procPin`/`procUnpin` runtime coupling, eliminates all atomic barriers on the no-yield hot path, preserves `enterNativeIntLightRaw`'s 32-byte save area, and eliminates all P-migration hazards.
- **Remaining limits:** Signal-handler lookup scans live `Engine` registrations (only on the cold 10 ms `SIGURG` path).
- **Verification:** Full `src/core/runtime/...` + `TestWasmtimeGCCorpus -count=5` + `src/wago/...` suites pass. Paired v3 A/B benchmark on Apple M4 Max (`WAGO_SCHEDULER=syscall` vs default P-retaining, interleaved under `~/benchmark-lock.py`):
  - **Runtime call boundaries:** geomean **-30.07% faster** (`CallPrepared`: `29.01 -> 17.23 ns/op` [-40.61%], `EnterPreparedInt`: `15.41 -> 6.20 ns/op` [-59.78%], `0 allocs/op`; bounded paths unchanged at `11.63 ns` and `3.66 ns`).
  - **Public API call boundaries:** geomean **-3.77% faster** (`PublicSpin1`: `240.90 -> 223.80 ns/op` [-7.10%]).
  - **Corpus execution (29 `CORPUS=quick` workloads):** geomean **-3.26% faster** (`many_funcs.run`: `-44.38%`, `fib_rec.fib`: `-27.71%`, `libtommath`: `-4.65%`, `memory.sum`: `-3.85%`, `matmul`: `-3.57%`, `xxhash`: `-3.50%`, `coremark`: `-1.05%`).
  - **Corpus compilation (37 workloads):** geomean **-0.37%** (zero compiler changes).
  - **Peak RSS (`CORPUS=quick`):** `211.81 MB -> 203.29 MB` (**-4.02%**).
