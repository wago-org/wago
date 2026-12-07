# ARM64 compiler refactor: first 148-contract comparison

This is an intermediate measurement, not qualification of the compiler goal.
The baseline is main commit `266b67c7b947b363c04802c3500a10646dd22984`;
the candidate is `83b8bce9c`. Both comparison binaries were built with Go
1.27.1 on Darwin ARM64. The host was on AC power, and the shared host lock
covered each batch. Other processes were present; the execution run's starting
load averages were 4.60, 4.11, and 4.67. These are not idle-host results.

The workload manifest contains 148 distinct wasm.fyi artifacts and contracts;
each artifact was checked against its recorded SHA-256 before compilation.
The local manifest SHA-256 is
`74b685db579f3d6d9370d8cc62d55809578087647d00a65e57c2e47c99738209`.
It is a recorded cohort, not a claim that the live catalog cannot change.

| Metric | Candidate / main | Measurement |
| --- | ---: | --- |
| Cold compile | 0.9887 geometric, 0.9912 arithmetic | Median of three paired fresh processes per contract |
| Peak compile-process RSS | 1.0102 geometric and arithmetic | Same fresh processes; includes input and process overhead |
| Steady execution | 0.9978 geometric, 0.9982 arithmetic | Mean of five paired launches, nine timed samples each |

Compile used the public `Compile` path, one function worker and `GOMAXPROCS=1`.
RSS is `/usr/bin/time -l` maximum resident set size for the compile-only
process, not instantiation or guest RSS. The execution adapter prepared each
artifact, ran three warmups and nine timed samples per launch, and checked the
recorded result oracle on each sample. All 148 contracts passed on both builds.
These execution figures are preliminary: five launches and background activity
leave outliers uncertain, and timer resolution affects the smallest operations.
For example, the measured execution ratios included grid pathfinding at 1.100
and ML inference at 1.054; the grid confidence interval included parity.

A separate compile of each artifact compared the SHA-256 and length of its
native image: all 148 candidate images matched main. This checks image bytes,
not every piece of compiled metadata. An earlier large-data-specific comparison
also checked public data metadata for esbuild and SQLite, and tests cover data
ownership after the source and public views are mutated.

The fresh-process compile measurements include noise: only three pairs were
collected and some sub-millisecond individual contracts varied by more than 10%.
The RSS increase is small in absolute terms but opposite the goal. On the
separate larger esbuild sample, the candidate before the final branch-target
filter was 5.5% faster and used 8.2% less peak RSS in an eight-pair comparison.
That data-heavy result does not represent the full cohort.

A subsequent isolated giant-body probe reproduced a slowdown after the branch
filter. Profiles attributed substantial time to native image staging and memory
system calls; changing the staging threshold did not materially improve cold
compile and slightly increased RSS, so that experiment was discarded. The
cause of the slowdown remains unproven.

The requested 30% compile-time and 31% RSS reductions remain unmet. Next work
needs to reduce costs shared by ordinary functions and fixed process overhead,
then repeat cold-process and execution measurements with enough samples to
resolve outliers. Preserve the native-image and result-oracle checks while
changing lowering.

Raw local evidence is under
`/Users/work/Code/Wago/benchmark-evidence/inline-analysis-266b67c7/`:
`full-compile-three.jsonl`, `full-exec-five/`, and `full-native-parity.json`.
The first single-sample execution sweep verified both oracles for all 148
contracts but its summary script divided by zero on a timer-resolution-zero
host-call sample; it is not used for the table above.

## Darwin large-image staging probe

A later isolated experiment used an unlinked file-backed mapping for the native
image and `MS_INVALIDATE` to release completed pages, first during function
emission and again while patching call relocations in function order. The
probe preserved esbuild's native-image hash and size. It is not a production
implementation: its ownership, failure, concurrency, first-call, and execution
paths still need full qualification.

With Go 1.27.1, `GOMAXPROCS=1`, and one function worker, paired fresh-process
esbuild results against `6f762f0be` were:

| Retirement batch | Pairs | Compile time | Peak compile-process RSS |
| --- | ---: | ---: | ---: |
| 64 KiB, synchronous | 12 | +20.5% | -38.5% |
| 64 KiB, asynchronous | 12 | +16.6% | -38.5% |
| 1 MiB, asynchronous | 12 | +12.8% | -37.8% |
| 4 MiB, asynchronous | 8 | +11.0% | -36.7% |
| 8 MiB, asynchronous | 8 | +9.2% | -32.4% |

The compile-time increase fails the goal, so the prototype was removed from the
branch. The results identify a meaningful resident native-image cost and the
price of writing and revisiting it; reducing that cost requires a different
emission/fixup design, not simply enabling file staging. In particular, any
future design should measure bounded output buffering and patching without
refaulting the entire image, and must preserve exact native bytes, ownership,
error cleanup, and first-call behavior. The experimental patch and standalone
Darwin file are saved alongside the raw `darwin-file-stage-*.jsonl` captures in
the evidence directory above; they are not included in the compiler build.

A separate floor probe used the same linked executable, input read and runtime
configuration as the compile probe, but stopped just before `Compile`. In 12
paired fresh processes, its median RSS was 6,152,192 bytes for tiny versus
8,167,424 bytes with compilation, and 6,471,680 versus 9,846,784 for PCRE2.
This is not a universal lower bound: it includes the particular probe, Go
runtime, input, and host. It does show why compiler scratch alone cannot account
for a 31% reduction on every small workload under this measurement method.

## Function-buffered Darwin staging

A subsequent implementation buffers one function's native emission and batches
writes to an unlinked private staging file. It retires completed fixup pages in
bounded groups and reads the file directly into a JIT mapping at activation.
File-creation and write failures fall back to the normal heap image. The
reported emission scratch includes the reusable function and write buffers;
function buffers above 2 MiB are not retained for the next function.

On the same ARM64 host and exact main baseline, 12 paired fresh-process samples
for esbuild measured 692.8 ms to 644.8 ms compile time (-6.9%) and 107.7 MB to
66.0 MB peak compile-process RSS (-38.7%). SQLite measured -6.5% compile and
-2.7% RSS. The 148-contract cohort, measured with five pairs per contract,
showed a 1.5% geometric-mean compile improvement and a 0.6% RSS increase; most
of those artifacts do not select the large-image path. These samples are not an
idle-host qualification and do not meet the full-cohort targets.

The esbuild WASI command passed its exact stdout and exit oracles. Its separate
instantiation samples increased from a mean of 5.8 ms on main to 12.0 ms (five
paired launches); the file read moves work to activation. First-call and steady
command execution were within a few percent of main in three-pair samples, too
few to resolve small differences. Native images matched main for esbuild and
all 148 recorded cohort artifacts. The extra instantiation latency is a known
tradeoff, not part of the compile-only RSS measurement.

The file path is an unlinked temporary file with bounded in-memory buffers and
an owned descriptor; native code is not published executable until activation.
Tests exercise streamed image integrity, fixup visibility through the retained
file, write-failure fallback, pending trap-body lookback, activation and
cleanup. Raw captures are `darwin-staging-final-v-main-{large,cohort}.jsonl`,
`darwin-stage-final-{instantiate,first,steady}/`, and
`darwin-staging-final-native-parity.json` in the evidence directory above.

## Follow-up scratch and configuration probes

On the same 148 artifacts, increasing the validator's inline operand and
control stacks did not produce a repeatable material improvement. Moving the
Darwin staging buffers out of the common code-buffer structure also did not
improve the cohort. Neither change was retained.

A packed configuration experiment replaced the eagerly constructed optimization
map with an immutable selection and materialized the map only for overrides or
inspection. Its final seven-pair cohort repeat measured 1.4% slower compilation
and 0.4% lower RSS; a 40-pair sample of tiny, CoreMark, yyjson and PCRE2 was
0.5–2.3% slower per workload. A narrower version retained a small map for the
settings read on the public compile path. Its seven-pair cohort result was
0.1% slower compilation and 0.2% lower RSS. These changes were discarded: the
small RSS reductions did not justify the additional configuration machinery or
the observed compile-time cost. These comparisons use the committed staging
implementation as their baseline, not main. Raw captures are
`validator-v{8c1,8c4,4c2}.jsonl`, `staging-owner-cohort.jsonl`,
`packed-final-{repeat,small-repeat}.jsonl`, and `sparse-config-cohort.jsonl`
in the evidence directory.

A current repeated PCRE2 compile profile attributed most sampled CPU time to
native-code stores and mapping-related system calls; this profile includes
repeated compiles in one process and is a hotspot guide, not a fresh-process
latency measurement. A trial moved Darwin medium-sized images from anonymous
mapped staging to heap staging. Seven paired fresh-process samples across the
148 artifacts showed 0.1% lower compile-time geometric mean and essentially
unchanged RSS; PCRE2 and yyjson RSS rose 1.3% and 2.0%, respectively. The
trial was discarded. Its raw capture is `heap-medium-cohort.jsonl`.

Two ARM64 encoder experiments were built with Go overlays. Replacing the
word writer with a four-byte append increased seven-pair cohort compilation
and RSS geometric means by 1.8% and 1.5%; making the existing writer non-inlined
changed compilation by -0.3% and RSS by effectively zero. Neither was
retained. Raw samples are `asm-{append,noinline}-cohort.jsonl`.

A single PCRE2 compile with `runtime.MemProfileRate=1` attributed about 382 KiB
of Go allocation outside the 304 KiB input read. The largest individual
compiler allocation sites were control-merge sidecars (62 KiB), validator
control stacks (48 KiB), and backend control stacks (42 KiB). This is an
allocation census, not a physical-RSS breakdown: it excludes mapped/off-heap
memory and profiling changes allocation costs. It suggests these Go heap sites
alone cannot explain most of the fresh-process RSS. The raw profile is
`current-pcre-allocs.pb.gz`; `current-pcre-compile.cpu` is the repeated-compile
CPU profile described above.

An in-place slice extension in the ARM64 word writer removes a Go write-barrier
check on the hot path without changing emitted bytes. Against the committed
staging implementation, nine and fifteen paired samples across the 148
artifacts measured compilation geometric means 1.0% and 0.7% lower respectively,
with RSS within 0.1%. These sub-percent timing results are sensitive to host
noise. The ARM64 encoder, backend and public API test suites passed; all 148
native images matched main, and a TinyGo build ran the tiny addition fixture.
The raw captures are `asm-inplace-{cohort,repeat}.jsonl`.

A variant that kept a local copy of the newly extended encoder slice removed
additional host instructions but measured 0.4% slower on a 15-pair cohort
comparison, with unchanged RSS; it was discarded. A separate diagnostic built
the current compiler with Go PGO using the repeated PCRE2 compile profile.
Across nine paired cohort samples it measured 1.1% lower compile-time geometric
mean and unchanged RSS, with both gains and regressions across individual
workloads. This profile-specific build is not a general solution and was not
committed. Captures are `asm-inplace-local-cohort.jsonl` and
`pcre-pgo-cohort.jsonl`.

The earlier instrumented public-path capture (`/tmp/wago-pipeline-phases-v2.jsonl`)
measured median backend times of 0.644/0.770 ms for CoreMark,
5.668/6.335 ms for yyjson, and 7.649/8.866 ms for PCRE2 (backend/total,
12 fresh samples each). Validation medians were 0.042, 0.297 and 0.570 ms.
Instrumentation adds overhead, and these are not current-main comparisons;
they bound the value of optimizing validation alone and direct further work
toward backend emission and its memory footprint.

A bounded backend experiment extended the existing pure-integer run to consume
validated i32/i64 constants, leaving malformed immediates to the ordinary
reader. Entering the run only after an integer opcode was flat on a nine-pair
cohort capture. Allowing a constant to start a run measured 0.7% faster in a
nine-pair capture but effectively unchanged in a 15-pair repeat; CoreMark was
5.2% slower in the latter. RSS moved by less than 0.4% on each cohort capture.
All 148 native images matched the existing encoder, but the inconsistent timing
did not justify the extra path, so neither variant was retained. Raw captures
are `const-run-cohort.jsonl`, `const-run-start-cohort.jsonl`, and
`const-run-start-repeat.jsonl`.

The ARM64 operand tape uses pointer-free 24-byte nodes with bounded chunk
reuse; custom pointer-bearing data lives in a sidecar. **Correction:** the
previous overlay builds intended to compare mapping thresholds did not change
the public compile path: its direct ARM64 handoff left mapped operand scratch
disabled. Their small differences were binary-layout or measurement noise and
do not compare arena policies. Raw controls remain
`arena-{heap-cohort,late-cohort,late-repeat}.jsonl`.

An overlay reset only the active lengths of the reusable control-merge and
root sidecars instead of clearing their full capacities. The nine-pair cohort
capture showed 0.4% lower compile time and 0.2% lower RSS. In eight paired
large-input samples SQLite was 2.1% faster, esbuild unchanged, and the
synthetic giant body 1.3% faster; in a 12-pair repeat SQLite and esbuild were
unchanged and the giant body was 2.2% faster. Since the giant is a single body,
a between-function reset is not an established explanation for that movement.
The probe was discarded pending a causal demonstration. Captures are
`ctrl-active-{cohort,large,large-repeat}.jsonl`.

A diagnostic eagerly zeroed the anonymous native staging mapping before
emission to test whether batching demand-page touches improved compilation.
Across nine paired cohort samples, compile time was effectively unchanged
(-0.3% geometric mean), while PCRE2 peak RSS increased 2.8% and yyjson RSS
increased 1.2%. The probe was discarded. The capture is
`prefault-native-cohort.jsonl`.

A diagnostic run disabled the existing bounded shared-scalar planner using
`WAGO_SHARED_SCALAR=0`, forcing its eligible functions onto the established
target backend. On nine paired cohort samples this was 1.9% slower in compile
time and effectively unchanged in RSS. Native size changed, so this is not a
byte-parity experiment or an execution qualification, and the setting was not
retained. It indicates that removing this planner outright does not expose the
needed compilation savings. The raw capture is `no-scalar-cohort.jsonl`.

A further encoder overlay used `append` followed by a 32-bit store. Go 1.27.1
reported that it could inline this writer (cost 24 versus 92 for the current
writer), but nine paired fresh-process cohort samples measured 5.3% slower
compilation and 1.5% higher peak RSS. This is a whole-binary result, not proof
of a specific instruction-cache cause. The overlay was discarded; raw samples
are `asm-inline-word-cohort.jsonl`.

An overlay added a two-bit summary to existing function hints so the inline
planner could reuse the hint scanner's proof that a short integer body contains
only its allowed nontrapping operations. The old body walk remained the fallback
when no summary was available. Across nine- and 15-pair cohort captures,
compile geometric means were 0.5% and 0.1% lower and RSS was 0.3% lower; the
synthetic many-inline-target case was 0.5% slower in 30 pairs. The extra
per-opcode check may offset the removed short scan, and the results do not
justify retaining this prototype. It was not correctness-qualified. Raw
captures are `inline-summary-{cohort,repeat,many}.jsonl`.

A bounded finalizer overlay recorded up to 64 conditional-branch-pair sites in
the existing branch-target scan and reused them instead of scanning the entire
native body again. Overflow retained the original full scan. All 148 native image
hashes matched the existing compiler. Nine paired cohort samples showed 0.6%
slower compilation and 0.1% lower RSS; eight-pair large samples were flat for
SQLite and 1.5–1.7% faster for esbuild and the synthetic giant body. These
mixed, small differences do not establish a general gain, and the prototype was
not retained or otherwise correctness-qualified. Raw captures are
`branch-sites-{cohort,large}.jsonl`.

## Refreshed exact-main comparison

Rebuilt both public compile probes and execution adapters from a fresh archive
of main `266b67c7b947b363c04802c3500a10646dd22984` and branch
`dc1fe3ae1543d866480a972ff790455943bf75ea`, with Go 1.27.1, one function
worker and `GOMAXPROCS=1`. The machine was on AC power. The shared lock covered
each measurement batch; other processes were present (the execution capture's
start load averages were 3.97, 4.27 and 3.89).

Fifteen paired fresh-process samples of each of the 148 contracts measured
compile-time candidate/main geometric and arithmetic means of 0.9843 and
0.9847, and peak compile-process RSS means of 1.0063 for both. Individual
compile medians included tiny +8.5%, CoreMark +1.0%, yyjson -5.9% and PCRE2
-7.8%; these short-run outliers warrant further sampling. Twelve paired large
samples measured SQLite 86.0 to 81.1 ms and 17.5 to 17.0 MB RSS; esbuild 690.4
to 649.8 ms and 107.7 to 66.0 MB; and the synthetic giant body 2.30 to 2.26 ms
and 9.31 to 9.40 MB. RSS is compile-only maximum resident set size, not guest
or instantiated RSS.

All 148 recorded execution oracles passed on both builds. Three paired
launches with nine samples per contract gave candidate/main execution geometric
and arithmetic means of 1.0085 and 1.0107. Follow-up runs of 30 launches with
51 samples per launch changed the apparent map-point-segment ratio from 1.207
to 0.965, ML k-NN from 1.212 to 1.017, and Wasm-to-host call from 1.675 to
1.051; the latter's reported interval includes parity. The tiny-add timings
varied sharply between captures, so neither its ratio nor small execution
outliers establish parity or regression. Native bytes had matched main in the
previous 148-artifact check. These results are not an idle-host qualification
and do not meet the requested compile and RSS targets.

Raw evidence: `verified-main-current-15.jsonl`,
`verified-main-current-large.jsonl`, `verified-main-current-exec/`, and
`verified-main-current-outliers/` under the evidence directory above.

## Mapped operand handoff

The ordinary ARM64 public compile handoff now passes the existing mapped
operand-scratch option, matching the wrapper it bypasses. The arena is bounded,
contains pointer-free nodes, and is released after the worker finishes. The
heap path remains the fallback where staging or mappings are unavailable.

Against the immediately preceding branch, nine- and 15-pair cohort samples
measured compile geometric means +0.1% and -0.5%, and RSS -0.25% and -0.26%.
Twelve pairs on SQLite and esbuild were within 0.6% for both metrics. The
synthetic giant body measured 8.0% lower RSS in the first 12 pairs and 7.8%
lower in a 40-pair repeat; compile time was 1.2% slower in the repeat. This
is an isolated giant-body gain, not the requested cohort-wide target. Native
images matched for all 148 cohort artifacts and the giant body. ARM64 backend
and public API tests passed, as did race-tested mapped-arena lifecycle tests;
a TinyGo build ran the tiny addition fixture. Captures are
`map-operand-handoff-{cohort,repeat,large}.jsonl` and
`map-operand-giant-repeat.jsonl`.

A paused-process `vmmap` probe of the same executable and tiny input reported
2,112 KiB resident in its own `__TEXT` mapping before compilation and 3,472 KiB
after compilation. This is a single snapshot, not peak RSS or a breakdown of
the timing probe's RSS, and macOS physical footprint is a different metric.
The detailed and summary captures are `vmmap-tiny-{floor,compiled}*.txt` and
`vmmap-pcre-{floor,compiled}.txt`.

With the public mapped-operand handoff enabled, a new overlay raised the Darwin
mapping threshold from 8 KiB to 128 KiB of module bodies. Fifteen paired
cohort samples measured 0.25% lower compile-time geometric mean and 0.21%
higher RSS. The 13 artifacts whose total files were 8–128 KiB measured 0.48%
lower compile time and 0.41% higher RSS; file size is only an upper bound for
body size. The differences are small, so the existing threshold remains. Raw
samples are `active-arena-threshold-cohort.jsonl`.

## Operand lifetime compaction

The ARM64 operand arena now requests a rewind after its overflow grows and
when it becomes empty. At the next top-level instruction boundary, it compacts
at most 32 live tape records into the initial chunk, remapping deferred child
IDs. It declines if a child is absent, an inline frame or custom instruction is
active, register ownership is live, or the initial chunk cannot hold the
schedule. The new live-tree path is disabled in profiling and register-check
builds; their prior canonical-slot rewind remains available. Linux can release
now-unused mapped pages. This preserves current lowering and does not create a
module-wide IR.

On the synthetic giant body the diagnostic node-scratch peak envelope fell
from 976,896 to 18,432 bytes; 40 paired Darwin fresh-process samples measured
3.1% lower compile time and 3.5% lower RSS versus the immediately preceding
mapped-arena branch. A second giant body with a live constant showed the same
scratch change, 3.3% lower compile time and 2.5% lower RSS. A case whose live
value owned a register correctly declined the compaction and showed no material
gain. A 15-pair 148-artifact cohort sample measured 0.5% lower compile
geometric mean and 0.1% lower RSS. These scratch figures are diagnostics, not
RSS, and none of these results meets the overall goal.

All 151 native images (148 cohort artifacts plus SQLite, esbuild and the giant
body) matched the pre-compaction branch. All 148 execution oracles passed in
three paired launches; execution candidate/main geometric and arithmetic
ratios were 1.0029 and 1.0067, respectively, with noisy short-call outliers.
Backend, public API, register-check, Linux ARM64 mapped-arena, trap-effect and
concurrent race tests passed. A TinyGo build ran the tiny fixture. Three full
`wago_profile`-tag tests failed identically before and after this change; the
focused profile rewind tests passed. Raw captures include
`operand-empty-rewind-{giant,cohort}.jsonl`, `live-rewind-{cohort,prefix-giant,constant-giant}.jsonl`,
`giant{,-rewind}-ledger.*`, and `live-rewind-exec/`.

## Linux RSS target and measurement boundary

The requested target is now under 4 MiB mean, with 5 MiB as the upper bound.
The supplied Slipstream report uses 173 contracts, Wago main `5771e817`, Linux
x86-64, and adapter process-lifetime `wait4` RSS; every Wago row is exactly
26,845,184 bytes. In a separate Linux ARM64 VM experiment, a 40 MiB Go parent
launching `/bin/true` reported 46,976 KiB via the child's `wait4` rusage, while
a child reading its post-exec `/proc/self/status` showed 1,680 KiB and `wait4`
showed 45,896 KiB when launched by a similarly sized Python parent. Parent RSS
inheritance is therefore a plausible explanation for a constant process peak,
but the historical raw bundle was unavailable here, so its precise cause is
not established.

On this host's Linux ARM64 Docker VM with Go 1.27.1 and `GOMAXPROCS=1`, the
available 148-artifact cohort (144 IDs overlap the report's 173) averaged
9.22 MiB candidate and 9.27 MiB exact main in a fresh compile-only process,
using each workload's median of five paired samples. The probe read
`smaps_rollup` followed by `VmHWM` after Compile; this synchronizes resident
accounting but is a diagnostic post-compile read, not an independently sampled
true peak. Reading `VmHWM` alone reported only 7.05 MiB for the candidate and
understated this VM's resident accounting. A separate full Wago adapter run,
including setup, five verified compiles, result verification and instantiation,
measured 11.97 MiB candidate and 11.85 MiB main across three paired launches.
All 148 adapter result checks passed. These boundaries, artifacts and
architecture differ from the historical report; neither mean meets 4–5 MiB.

The VM had transparent huge pages set to `always`. In one tiny-module
`smaps` snapshot, default Go used 4 MiB of anonymous huge pages and total RSS
was about 10.3 MiB. `GODEBUG=disablethp=1` removed those huge pages and the
snapshot was about 6.8 MiB. A separate five-pair cohort run with that setting
measured 6.86 MiB candidate mean using the synchronized probe. This is a
runtime-configuration diagnostic, not a default-build result or a completed
solution. Raw files are `linux-arm64-{selfrss,rollup,rollup-nothp,adapter-sync}-148.jsonl`
and `wago-smaps-{,nothp}*` in the evidence directory.

With huge pages disabled, a tiny-module Linux ARM64 page-map probe found 427
additional resident executable pages after compilation (about 1.67 MiB).
The page ranges overlap backend, public API, and validator code; overlap does
not prove that every function in a resident page executed because the kernel
may fault in adjacent pages. The capture is `linux-tiny-pagemap.json`.

To test the cost of that fault-ahead, a diagnostic executable applied
`MADV_RANDOM` to its own executable mapping before compiling. Five paired
samples per artifact, with `GODEBUG=disablethp=1` and `GOMAXPROCS=1`, reduced
the synchronized mean from 6.87 to 6.10 MiB but increased the compilation
geometric mean by 441%. The timing excludes the advice setup itself. This
intrusive process-wide intervention is not a viable compiler optimization and
was not shipped; it also does not reach the RSS target. Raw samples are
`linux-arm64-random-exec-148.jsonl`.

### Linux CPU profile

The Darwin PCRE2 profile above is not representative of the Linux hot path.
A separate Linux ARM64 Go 1.27.1 CPU profile of 1,000 public-path compiles of
the recorded PCRE2 artifact, with one worker and `GOMAXPROCS=1`, attributed
10.9% of samples to function-hint scanning, 5.8% to function validation, and
81.7% cumulatively to function compilation. The latter includes 72.2% in the
body loop and 5.8% in peephole finalization. The former totals overlap their
children; these are sample proportions, not additive stage timings. Indexed
reuse validation accounted for 2.6% cumulatively. Native word stores accounted
for only 1.6% flat here, unlike the Darwin profile. Repeated compiles in one
process are a hotspot guide, not a cold-latency measurement. The profile is
`linux-pcre-compile.cpu` in the evidence directory.

An experimental finalizer combined indexed-base reuse validation for opaque
data ranges with the existing native-word scan, retaining explicit jump-table
target checks. Focused tests compared it with the standalone validator for
opaque branch-shaped data, indirect-branch suffixes, and invalid table and
branch targets. Five paired samples across the 148-artifact cohort showed a
0.3% higher compile-time geometric mean and 0.5% higher peak-RSS geometric
mean on Darwin. The same five-pair Linux ARM64 comparison was flat for compile
time (+0.01% geometric, +0.8% arithmetic), while synchronized post-compile
RSS increased 3.1% geometric and 4.2% arithmetic; PCRE2 compilation alone was
2.3% faster. These small samples are noisy, and the Linux RSS result is subject
to the transparent-huge-page and measurement qualifications above. The
prototype was discarded because the cohort did not show a general gain.
Captures are `fused-opaque-finalizer-{darwin,linux}-148.jsonl`.

A hint-scanner experiment dispatched the immediate-free numeric opcode range
before its full switch, preserving the existing density and adjacent-op facts.
Focused hint tests passed. Seven paired Darwin cohort samples gave a 0.4%
lower compile geometric mean; five paired Linux samples gave a 1.2% reduction,
but a nine-pair Linux repeat narrowed that to 0.3%, and a nine-pair run with
`GODEBUG=disablethp=1` was 0.3% slower. Linux RSS moved in opposite directions
between the default runs and was unchanged with huge pages disabled. The
changes are too small and inconsistent to establish an improvement, and the
prototype was discarded. Captures are `hint-numeric-{darwin,linux,linux-repeat,linux-nothp}-148.jsonl`.

An allocation experiment reserved control-merge sidecars from the existing
maximum nesting hint, but only once a merge was needed. The initial variant did
not change PCRE2 allocations: that module saturates the depth threshold, which
previously selected lazy growth. Reserving a bounded 64-frame prefix for deep
modules reduced a `MemProfileRate=1` PCRE2 compile's total profiled allocation
from 667.84 to 652.34 KiB (including the 304 KiB input read). In nine paired
Darwin samples across the cohort, however, compile geometric mean increased
0.6% and PCRE2 increased 1.6%, while peak RSS geometric mean fell 0.1%.
The experiment was discarded. Allocation profiles perturb execution and are
diagnostics, not RSS. Captures are `control-capacity{,-deep}-148.jsonl` and
`wago-control-{alloc-baseline,alloc-candidate,deep-alloc}.pprof`.

### Caller-footprint diagnostic

The compile-only probe above links SHA-256 and JSON support and hashes the input
before its compile timer. A minimal caller using the same public API, without
those packages, was compared against that probe on the Linux ARM64 VM. Both
read the same 148 hash-verified artifacts and reported identical native-image
sizes. With five paired samples per artifact, default huge pages, and
`GOMAXPROCS=1`, mean synchronized post-compile RSS was 7.86 MiB for the
minimal caller versus 9.21 MiB for the original caller. With
`GODEBUG=disablethp=1`, the corresponding means were 5.48 and 6.96 MiB. The
minimal binary was 9.2 MiB on disk versus 14 MiB for the original probe.
These are different linked programs, not different Wago revisions; neither
result meets the default RSS target or replaces the adapter comparison.

The minimal caller also measured 22.3% lower compile-time geometric mean
under the default huge-page policy, even though its compilation call is the
same. On PCRE2 the individual median fell from 10.27 to 9.97 ms; the geometric
mean is more sensitive to small workloads. A separate five-pair experiment
with one identical linked probe toggled only the pre-timer SHA-256 computation:
disabling that computation changed compile geometric mean by +0.3% and RSS
geometric mean by -0.5%. Thus hashing alone does not explain the caller
difference. Program layout, initialization and other caller behavior remain
confounded. These timings are not a compiler improvement or an exact-main
comparison. Captures are `linux-lean-harness-148.jsonl` and
`linux-hash-toggle-148.jsonl`.

### Register-owned operand rewind

The operand arena can now compact a live schedule whose values own registers:
it remaps both register-owner arrays along with the nodes and deferred edges.
An owner outside the live schedule still rejects the rewind before mutation.
Pinned registers, inlining and other prior conservative boundaries remain.
On the giant live-prefix fixture, the diagnostic peak scratch envelope fell
from 583,680 to 18,432 bytes. Thirty paired Darwin samples against the preceding
branch showed 0.6% lower compile time and 0.6% lower RSS; seven paired samples
on the 148-artifact cohort showed 0.3% lower compile geometric mean and 0.2%
lower peak-RSS geometric mean. These small timing and RSS changes are not proof
of a general improvement and do not meet the overall goal.

All 149 native-image hashes matched the preceding branch. Full ARM64 backend
and public API suites, targeted Linux ARM64 tests, the public concurrency race
tests, and targeted register-check tests passed. A TinyGo 0.41.1 build using
Go 1.25.8 compiled the tiny fixture. Raw captures are
`wago-register-rewind-{giant,148}.jsonl`, `wago-register-native-parity.json`,
and `wago-register-ledger-{before,after}.*`.

An experiment extended the existing bounded integer run to route `local.get`
and integer constants through their ordinary lowering without returning to the
outer driver for each opcode. It stopped for instrumentation, active interval
control, effects, control flow, and pending arena rewind. Focused backend tests
passed, but seven paired Darwin samples showed a flat compile geometric mean
(-0.1%) and a 0.6% higher RSS geometric mean. Five paired Linux ARM64 samples
showed a 0.4% higher compile geometric mean and a 1.3% lower synchronized RSS
geometric mean. With no demonstrated compile gain, the prototype was discarded
before native-image and full correctness qualification. Captures are
`plainrun-{darwin,linux}-148.jsonl`.

### Exact-main refresh after register-owner rewind

The remote main reference still pointed to
`266b67c7b947b363c04802c3500a10646dd22984` at this refresh. Against its
previously built Go 1.27.1 Darwin ARM64 probe, the current branch measured a
1.64% lower cold-compile geometric mean and a 0.21% higher peak-RSS geometric
mean on the 148-artifact cohort, using 15 paired fresh-process samples per
artifact. Arithmetic means of the per-artifact ratios were -1.57% and +0.21%.
This is not an exact comparison with the historical 173-artifact Linux run.

The matching adapter comparison ran five paired launches with nine timed
samples each after three warmups. Every result oracle passed. The arithmetic
mean of per-workload execution ratios was 1.0072 and their geometric mean was
1.0037; these short samples alone cannot establish parity. Five initial
outliers were repeated with 30 paired launches and 30 samples per launch.
Candidate/main ratios for tiny addition, UTF normalization, Forth, register
VM, and Welford were 0.990, 0.995, 0.990, 1.005, and 1.000 respectively;
their bootstrap intervals all included 1.0. This repeat narrows those
particular outliers, not every possible workload regression. Host load was
4.27/4.09/4.09 at the first sweep's start and 5.14/4.29/4.16 at its end; an
immediate later power check reported AC. The capture is not an idle-host
qualification. Raw evidence is `register-vs-main-148.jsonl`,
`register-rewind-exec/`, and `register-rewind-outliers/`.

An ARM64 loop-lookahead experiment reused a compact local-write summary from a
call-free wrapper scan when lowering its immediately nested loop. Loops needing
scoped-constant or richer call proofs retained the original scan. Focused
control and live-through-local tests passed, and code-generation diagnostics
showed three reused scans in PCRE2. Nine paired Darwin cohort samples were
0.2% slower in compile geometric mean and 0.4% higher in peak-RSS geometric
mean. The extra function state and bookkeeping were not justified by this
coverage, so the prototype was discarded without full correctness or native
image qualification. Captures are `shared-loop-scan-148.jsonl` and
`wago-shared-loop-pcre.{out,err}`.

An ARM64 hint experiment removed ordinary-build count-only local-event
collection: the count only reserved space for the later interval-event scan,
while detailed diagnostics retained the full event tape. A bounded body-size
estimate reserved that later scratch instead. Focused hint and interval tests
passed, and all 148 native images matched. Nine paired Darwin cohort samples
without the estimate showed 1.0% lower compile geometric mean but 0.2% higher
RSS. With the estimate, a 15-pair Darwin repeat showed 0.3% lower compile and
unchanged RSS; nine paired Linux samples showed flat compile and a 0.6% lower
synchronized RSS geometric mean. Forty- and 60-pair Darwin repeats showed
tiny addition 2.5% and 2.3% slower, with PCRE2 0.4% and 0.8% faster. The
prototype was discarded: the small, mixed changes do not justify the additional
scratch-sizing policy. This was not fully correctness-qualified. Raw captures
are `event-count{,-v2,-linux}-148.jsonl` and `wago-event-key-repeat{,-2}.jsonl`.

On Linux ARM64, a small-image staging probe used anonymous mapped storage for
deferred native images below 64 KiB instead of the ordinary Go heap buffer.
Nine paired cohort samples showed a 0.8% higher compile geometric mean and
1.1% higher synchronized RSS geometric mean; a 15-pair repeat showed 1.8%
higher compile and 0.2% lower RSS. The tiny fixture's RSS moved in opposite
directions across the two runs. With `GODEBUG=disablethp=1`, nine paired
samples showed 0.3% higher compile and 0.1% higher RSS. The intervention did
not establish an improvement, was not correctness-qualified, and was
discarded. Captures are `wago-tiny-stage-linux{-148,-repeat-148,-nothp-148}.jsonl`.

An ARM64 inline-planning experiment used the existing complete byte-scanner
direct-call counts to skip candidates with no ordinary callers, while keeping
the old behavior for incomplete or AST-backed hints. Focused inline and tail
tests passed and all 148 native images matched. Nine paired Darwin cohort
samples showed a 0.1% higher compile geometric mean and 0.2% higher RSS;
12-pair large-input samples showed SQLite 0.8% faster and esbuild 0.3% slower.
A 50-pair repeat measured PCRE2 0.4% faster. These small, mixed results do not
justify the additional policy, so the prototype was discarded before full
correctness qualification. Captures are `wago-unused-inline-{148,large,key-repeat}.jsonl`.

An ARM64 `wago_codegenstats` census measured the retained operand-node scratch
peak envelope for each of the 148 artifacts after register-owner rewind. Its
mean was 7,971 bytes, median 6,144, and maximum 18,432. SQLite, esbuild and
the separate giant body each reported 18,432 bytes. As a deliberately
optimistic sizing exercise, shrinking every reported byte as if it came from a
24-byte record to a 20-byte record (16-byte hot record plus four bytes of
side storage) would save about 1,329 bytes per workload on average; treating
the whole record as 16 bytes with no side storage would save about 2,657 bytes.
Actual sidecars, overflow links, alignment and allocator behavior would change
those figures. These are capacity diagnostics, not RSS or a performance
projection, and instrumentation changes the build. They show that record
compression alone cannot account for the multi-megabyte cohort RSS gap in
this configuration. The capture is `operand-record-census.jsonl`.

### Planning cost and execution tradeoff probe

Using one Go 1.27.1 Darwin ARM64 probe binary and the same public API, a
diagnostic policy disabled 17 inline, loop, interval and local planning
options. A separate policy disabled ten native finalizer options. Both the
baseline and variants used `WithOptimizations`; the variant overrides were
resolved during compilation. In seven paired samples over the 148 artifacts,
the planning-disabled variant had an 8.5% lower compile geometric mean and
0.7% lower peak RSS; the finalizer-disabled variant had a 5.3% lower compile
geometric mean and 0.2% lower RSS. Disabling both groups together measured
11.7% lower compile and 0.9% lower RSS. These experiments change native code,
do not isolate individual optimization costs, and are not a mathematical
limit on what a structural refactor can save.

All 148 result oracles passed for each separate policy in five paired steady
execution launches of 15 samples. Planning-disabled variant/default execution
ratios averaged 1.0042 arithmetically and 1.0031 geometrically; the
finalizer-disabled ratios were 1.0050 and 1.0044. A longer 30-pair,
30-sample repeat for six planning-policy outliers measured grid pathfinding at
1.070 with bootstrap interval [1.020, 1.118]; the other five intervals
included parity. Four repeated finalizer-policy outliers had intervals
including parity. These are noisy host-local observations, not proof that the
remaining workloads or combined policy preserve execution. Individual-option
grid probes were also inconclusive: six 20-pair intervals all included parity.
No optimization was disabled in production. Raw data are
`wago-policy-{ceiling,combined}-148.jsonl`, `wago-policy-single-4.jsonl`, and
`policy-{planning,finalizer}-{exec,outliers}/` and `policy-grid-*/`.

An ARM64 finalizer probe recorded up to 64 store/load candidates during the
existing native-word scan and retained the full forwarding scan on overflow.
Focused tests passed, and native images matched for the 148-artifact cohort
plus SQLite, esbuild and the giant fixture. Nine paired Darwin samples were
flat for compile geometric mean and 0.4% higher for RSS; nine paired Linux
samples were 0.1% slower for compile and 1.3% higher for synchronized RSS,
although PCRE2 alone was 2.5% faster on Linux. The prototype did not show a
general gain and was discarded before full correctness qualification.
Captures are `wago-store-sites{,-linux}-148.jsonl`.

A separate Linux ARM64 diagnostic compared the same lean, compile-only caller
built with standard Go 1.27.1 and TinyGo 0.41.1 (using Go 1.25.8). It ran
nine alternating pairs per artifact under Docker with `GOMAXPROCS=1`, checked
artifact hashes externally, and sampled Linux `VmHWM` before closing the
compiled image. Across the 148 per-workload median peaks, mean RSS was 7.78
MiB for Go and 1.98 MiB for TinyGo; the medians were 6.87 and 1.92 MiB.
The TinyGo/Go compile-time geometric ratio was 0.874. This is a toolchain and
caller comparison on the candidate, not a candidate-versus-main result or an
RSS measurement of the full benchmark adapter. The two builds emitted
different native code sizes for all 148 artifacts, and the build produced
repeated warnings about reserved registers in asm clobber lists.

A TinyGo-built public-API invocation probe compiled and instantiated the tiny
`add` artifact, then returned 12 for arguments 7 and 5 on the first call and
100 further calls. No broader TinyGo execution or performance parity follows
from that smoke test. Raw compile samples and build warnings are
`wago-tinygo-go-lean-148.jsonl` and `wago-tinygo-invoke-build.log`.

An ARM64 nested-block probe reused an enclosing fallthrough scan's bounded
proof for directly nested blocks when the enclosing scan excluded calls.
Focused ARM64 and shared scanner tests passed. Nine paired fresh-process
Darwin samples on the 148 artifacts measured a 0.05% lower compile geometric
mean and 0.03% higher peak-RSS geometric mean; native code sizes matched.
These small differences do not establish a benefit, and matching sizes do not
prove matching bytes. The probe was discarded before broader qualification.
Raw samples are `wago-nested-proof-148.jsonl`.

An ARM64 operand-arena probe bypassed generic chunk lookup when allocating in
the first chunk. Existing ARM64 backend tests passed. Nine paired Darwin
samples across the 148 artifacts gave a 0.9% lower compile geometric mean;
a 15-pair repeat narrowed that to 0.2%. RSS was unchanged to within 0.05%
and native code sizes matched in both captures. The inconsistent small change
did not justify retaining the extra path, which was discarded before full
byte-level parity or correctness qualification. Captures are
`wago-first-alloc{,-repeat}-148.jsonl`.

A fresh-process Darwin ARM64 attribution probe timed the complete
`computeModuleHintsWithGrowCalls` call, including its sidecars and module
summaries, on the candidate branch. For each of the 148 hash-verified local
artifacts, nine alternating pairs compared an instrumented build to the same
uninstrumented source. The per-workload median hint time divided by the
uninstrumented median public compile time averaged 6.4% arithmetically and
6.3% geometrically (median 6.3%, maximum 11.1%). Tiny add was 5.0%, yyjson
8.1%, and PCRE2 11.1%. Instrumented/uninstrumented total compile time had a
1.034 geometric ratio: timer calls, per-compile printing, and changed binary
layout perturb this diagnostic, especially on tiny bodies. These fractions
are directional, not a strict optimization ceiling or a candidate/main delta.
They indicate that eliminating the hint pass alone would leave substantial
work to reach the 30% goal. Raw data and driver are
`wago-hint-attribution-148.jsonl` and `wago-hint-attribution.py`; the temporary
instrumentation was removed.

The ARM64 local-assignment path now looks up a local's register pin once before
choosing integer, vector or floating-point handling, rather than repeating the
same lookup. On the 148-artifact Darwin cohort, nine paired samples gave a
0.6% lower compile geometric mean and 15 paired samples gave a 0.5% reduction;
peak RSS differed by less than 0.04%. These small measurements are not proof of
a broad performance gain. All 148 native-image hashes and the giant fixture
matched the preceding branch. ARM64 backend tests and the public API package
passed. The repository-wide `go test ./...` failed only in TinyGo standalone
subtests because the active Go 1.27 toolchain is unsupported by TinyGo 0.41.1;
two representative TinyGo standalone test families passed when rerun with Go
1.25.8. The entire failing group was not rerun under that toolchain. Raw data
and logs are `wago-pin-lookup{,-repeat}-148.jsonl`,
`wago-pin-lookup-parity.json`, `wago-pin-lookup-tests.log`, and
`wago-pin-tinygo-tests.log`.

A 15-pair fresh-process Darwin ARM64 comparison after the pin-lookup change
used exact main `266b67c7b947b363c04802c3500a10646dd22984` and the same 148
hash-verified artifacts. Candidate/main per-workload median ratios were 0.9903
geometric and 0.9908 arithmetic for compile time, and 1.0024 for peak RSS by
either mean. The arithmetic mean of workload median compile times was 0.420 ms
for main and 0.406 ms for candidate; mean peak RSS was 8.677 and 8.698 MiB.
The Go 1.27.1 probe reported GOMAXPROCS=16 and requested one function worker.
Native code sizes matched; the earlier execution and byte-image comparisons do
not include a fresh execution capture for this final commit, though its images
matched its preceding branch. The host lock's historical power-saving notice
applies unless independently superseded. These results do not meet either
requested reduction. Raw samples are `wago-pin-v-main-148.jsonl`.

The complete `cli/manager/internal/standalone` package subsequently passed with
Go 1.25.8 and TinyGo 0.41.1 (`wago-pin-tinygo-full.log`), resolving the package
failure caused by selecting Go 1.27 for the previous full-suite run. This was a
package rerun, not a complete repository-wide rerun under Go 1.25.8.

The final pin-lookup code was also compared with exact main using five paired
steady-execution launches per artifact, with three warmups and nine timed
samples per launch. All 148 result oracles passed. Candidate/main ratios
averaged 1.0216 arithmetically and 1.0122 geometrically; the arithmetic mean
was strongly affected by an initial 3.46 ratio for the nanosecond-scale tiny
addition test. Six apparent regressions were repeated with 30 paired launches
and 30 samples per launch. Their candidate/main ratios and bootstrap 95%
intervals were: tiny add 1.007 [0.955, 1.062], yyjson 0.983 [0.952, 1.018],
vision Otsu 1.008 [0.9999, 1.020], k-means 0.996 [0.981, 1.010], GCD 1.009
[0.974, 1.045], and CORDIC 1.012 [0.954, 1.076]. These repeats include parity
but do not establish parity for all workloads. The first sweep's host load
was 6.25/5.35/5.21 at start and 5.22/5.17/5.14 at end; a subsequent power
check showed AC. Neither capture establishes an idle-host result. Raw trials,
oracle checks and audits are `wago-pin-v-main-exec/` and
`wago-pin-v-main-outliers/`.

ARM64 local-reference realization now checks the common eligibility of the
square and shifted-binary snapshot recognizers once, invoking them only for a
matching pinned integer local. Two 15-pair fresh-process Darwin cohort runs
against the preceding branch measured 1.0% and 0.9% lower compile geometric
means, with RSS 0.22% and 0.17% higher. All 148 cohort native-image hashes and
the giant fixture matched the preceding branch. ARM64 backend and public API
tests passed; a Linux ARM64 TinyGo 0.41.1 build with Go 1.25.8 succeeded and
repeated the compiler's reserved-register clobber warnings. The small timing
and RSS differences are not proof of a broad gain or of the overall goal.
Raw captures are `wago-snapshot-check{,-repeat}-148.jsonl`,
`wago-snapshot-check-parity.json`, and `wago-snapshot-tests.log`.

A shifted-register selector probe avoided entering the recognizer when neither
binary operand was deferred. ARM64 backend tests passed, but 15 paired Darwin
cohort samples measured a 0.22% higher compile geometric mean and 0.02% higher
peak-RSS geometric mean; native code sizes matched. The prototype was discarded
before byte-image and broader correctness qualification. Raw samples are
`wago-shift-guard-148.jsonl`.

A linear-expression planner probe rejected a depth-two tree with a direct
leaf before collecting coefficients: that shape cannot satisfy either
existing profitable-plan threshold. ARM64 backend tests passed. Fifteen paired
Darwin cohort samples measured a 0.4% lower compile geometric mean and 0.14%
higher peak-RSS geometric mean, with matching native code sizes. This small
single-run change does not establish a benefit, and the prototype was removed
before broader qualification. Raw samples are `wago-linear-depth-148.jsonl`.

A code-locality probe temporarily moved five hot ARM64 source files earlier in
Go's input order. The linked host-code addresses changed and ARM64 backend
tests passed. Fifteen paired Darwin samples across the cohort measured a 0.15%
lower compile geometric mean and 0.11% lower peak-RSS geometric mean. On
Linux ARM64, using a lean compile-only caller, nine paired samples measured
0.6% lower compile and 2.1% lower synchronized RSS geometrically; a 15-pair
repeat measured 1.2% lower compile but 0.5% higher RSS. Mean Linux peak RSS
shifted from 7.75 to 7.58 MiB in the first capture and from 6.28 to 6.32 MiB
in the repeat. These are different linked host programs, the Linux runs are
sensitive to page residency and huge-page behavior, and matching native code
sizes do not establish identical images. The source files were restored; this
layout-dependent probe was not qualified for production. Raw samples and the
Linux driver are `wago-hot-layout{,-linux,-linux-repeat}-148.jsonl` and
`wago-hot-layout-linux.py`.

A guarded-memory grow-call summary probe reduced edge chunks from 2,048 to 256
entries, lowering the first edge allocation from 16 KiB to 2 KiB while retaining
the existing total-edge bound. Shared, ARM64 backend and public API tests
passed. Fifteen paired Darwin cohort samples showed a 0.04% lower compile
geometric mean and 0.16% lower peak-RSS geometric mean; native sizes matched.
The smaller chunks add allocations for large graphs, and this capture does not
establish a process-level benefit that justifies that tradeoff. The prototype
was discarded before byte-image qualification. Raw samples are
`wago-grow-chunk-148.jsonl`.

ARM64 control-merge scratch now moves overflow end sites, cold edges and
exception data to a lazy sidecar; its common record is 64 bytes instead of
112. Sidecars are cleared and reused by control depth during a function and
released with the existing scratch lifetime. The first version allocated a
sidecar repeatedly: a `MemProfileRate=1` PCRE2 census rose from 667.84 to
677.28 KiB including the 304 KiB input read. The revised version reuses
sidecars and measured 665.69 KiB in that census. Allocation profiles perturb the
run and are not RSS.

Two 15-pair Darwin cohort captures for the revised version against its preceding
branch measured 1.6% and 2.0% lower compile geometric means and 0.55% and
0.69% lower peak-RSS geometric means. All 148 native-image hashes plus the
giant fixture matched the preceding branch. ARM64 backend, public API,
register-check and public race tests passed; targeted Linux ARM64 control
scratch tests and a TinyGo 0.41.1 build with Go 1.25.8 passed. TinyGo again
emitted reserved-register clobber warnings. These small measurements do not
establish the overall target. Raw captures include
`wago-merge-{extra,reuse}{,-repeat}-148.jsonl`, allocation profiles,
`wago-merge-reuse-parity.json`, and `wago-merge-reuse-{tests,portability}.log`.

A follow-up prototype retained cleared control-merge sidecars across functions
within the same worker. Its PCRE2 `MemProfileRate=1` census fell from 665.69
to 659.70 KiB including the 304 KiB input read; this is allocation accounting,
not RSS. ARM64 backend and public API tests passed, including a reset-lifetime
test. Two 15-pair Darwin cohort captures showed 0.86% and 0.26% lower compile
geometric means with essentially unchanged peak RSS; PCRE2 compilation was
0.55% and 0.87% slower. The inconsistent gain and per-function clearing cost
did not justify retaining extra objects across functions, so the prototype was
removed before byte-image qualification. Raw captures are
`wago-cross-merge{,-repeat}-148.jsonl` and `wago-cross-merge.pprof`.

After the compact-merge commit, fresh-process comparisons against exact main
`266b67c7b947b363c04802c3500a10646dd22984` used the same 148 local artifacts.
On Darwin ARM64 with `GOMAXPROCS=16` and one function worker, 15 paired
samples gave candidate/main compile ratios of 0.9790
geometrically and 0.9795 arithmetically; peak-RSS ratios were 0.9977 by both
means. Arithmetic means of workload median compile times were 0.420 ms for
main and 0.401 ms for candidate, and mean peak RSS was 8.680 and 8.660 MiB.

A separate nine-pair Linux ARM64 Docker capture with `GOMAXPROCS=1` and the
synchronized `smaps_rollup`/`VmHWM` probe gave compile ratios 1.0039 geometric
and 1.0085 arithmetic, with average workload medians 1.247 and 1.255 ms.
Peak-RSS ratios were 0.9950 geometric and 1.0073 arithmetic, with average
workload medians 9.277 and 9.234 MiB. This diagnostic samples after compilation,
not an independently observed instantaneous peak; transparent huge pages and
VM accounting can change it. Both probes used standard Go 1.27.1, though the
baseline Linux binary was built in the Linux environment and the candidate was
cross-built on Darwin. Neither platform comparison meets the requested targets.
Raw data are `wago-merge-v-main-148.jsonl` and
`wago-merge-linux-v-main-148.jsonl`.

A control-frame prototype moved variable signature/base-type slices into the
existing rare merge sidecar, shrinking the common frame from 72 to 48 bytes.
The ARM64 backend and public API tests passed. Two 15-pair Darwin cohort
captures showed compile geometric means 0.27% lower and 0.04% higher, while
peak RSS rose 0.68% and 0.75%; native code sizes matched. A `MemProfileRate=1`
PCRE2 census showed control-frame growth allocation falling from 42.05 to
23.91 KiB, but sidecar allocation rose from 20.31 to 50.16 KiB, and total
profiled allocation rose from 665.69 to 676.30 KiB including the 304 KiB input
read. These are allocation diagnostics rather than RSS attribution. The
prototype was discarded before native-image and broader qualification. Raw
captures are `wago-frame-types{,-repeat}-148.jsonl` and
`wago-frame-types.pprof`.

An indexed block-signature probe used the existing inline scalar frame type for
zero-parameter signatures with at most one result, avoiding their per-occurrence
machine-type slice allocation. ARM64 backend and public API tests passed. Two
15-pair Darwin cohort captures measured 0.55% and 0.44% lower compile geometric
means, with peak RSS 0.15% and 0.21% higher; native code sizes matched. The
small effect did not justify the additional representation path under the RSS
goal, so the prototype was removed before native-image and full correctness
qualification. Raw samples are `wago-indexed-scalar{,-repeat}-148.jsonl`.

A bounded worker-local cache prototype reused translated indexed block
signatures across functions, with eight direct-mapped entries and a 64-type
limit per signature. Eviction left signatures borrowed by open frames intact,
and module identity was checked. ARM64 backend and public API tests passed,
including eviction and module-isolation checks. Fifteen paired Darwin cohort
samples measured 0.68% higher compile and 0.41% higher peak-RSS geometric
means; native sizes matched. The cache was removed before native-image and
broader correctness qualification. Raw samples are
`wago-block-cache-148.jsonl`.

A Linux ARM64 toolchain diagnostic built the same current source and lean
compile-only caller with standard Go 1.27.1 and Go 1.25.8, then ran nine
alternating pairs per artifact twice with `GOMAXPROCS=1`. With the VM's default
transparent-huge-page policy, workload-median peak RSS averaged 7.74/6.64 MiB
(Go 1.27/1.25) in the first capture and 7.77/6.64 MiB in the repeat. With
`GODEBUG=disablethp=1`, both captures averaged 5.36/5.15 MiB. The Go 1.25/1.27
compile-time geometric ratio was 0.937 then 0.909 with default settings and
0.936 then 0.912 with huge pages disabled. Native code sizes matched for all
148 artifacts, but these are different linked programs and sizes do not prove
identical native bytes or execution. The synchronized RSS reading is taken
after compilation; these captures do not replace a full adapter peak or a
same-toolchain main comparison. Toolchain choice materially affects this
particular caller's footprint, but neither default result reaches 4–5 MiB.
Raw captures and driver are `wago-go-runtime{,-repeat}-148.jsonl` and
`wago-go-runtime-compare.py`.

A validator control-frame probe stored nonempty block parameter signatures
indirectly, reducing the 64-bit frame size from 80 to 64 bytes at the cost of
an allocation for parameterized blocks. Wasm validator, ARM64 backend and public
API tests passed. In a `MemProfileRate=1` PCRE2 census, validator control-frame
growth allocation fell from 47.53 to 38.50 KiB, though total profiled
allocations differed in other sites and this is not RSS attribution. Fifteen
paired Darwin cohort samples measured 0.42% higher compile and 0.31% higher
peak-RSS geometric means; native code sizes matched. The prototype was removed
before native-image and broader feature qualification. Raw evidence is
`wago-validator-inptr-148.jsonl` and `wago-validator-inptr.pprof`.

A second validator-frame prototype represented borrowed block parameter types
as a typed pointer plus length, avoiding both a full slice header and a separate
allocation. Validator, ARM64 backend and public API tests passed. A PCRE2
`MemProfileRate=1` census measured 658.12 KiB total allocation versus 665.69
KiB for the preceding branch, including the same 304 KiB input read; allocation
censuses perturb execution and are not RSS measurements. Fifteen paired Darwin
cohort samples measured 0.36% higher compile and 0.33% higher peak-RSS geometric
means, with matching native code sizes. The additional unsafe representation
was discarded before native-image and broader portability qualification. Raw
evidence is `wago-validator-view-148.jsonl` and `wago-validator-view.pprof`.

A fresh-process Darwin ARM64 diagnostic timed `prepareIntervalEvents`, the
later local-access scan used by regional register planning. Nine alternating
pairs per artifact compared an instrumented build with the preceding branch,
using `GOMAXPROCS=1` and one function worker. The scan ran in 6 of 148
artifacts. Its per-workload median time divided by the uninstrumented median
public compile time averaged 0.16% across the cohort; among the six active
workloads it ranged from 2.3% to 5.1%. The instrumented/uninstrumented total
compile geometric ratio was 1.042, so timer, printing and binary-layout
perturbation limit precision. This is an attribution probe, not a strict speedup
ceiling: it indicates that fusing this particular scan cannot by itself move
the cohort close to the 30% goal. Temporary instrumentation was removed. Raw
samples and driver are `wago-interval-attribution-148.jsonl` and
`wago-interval-attribution.py`.

An ARM64 operand-arena probe tracked a conservative per-function union of local
references, allowing local-overwrite handling to skip a stack walk when a local
was absent. The mask included local-backed deferred memory and remained
conservative through operand rewinds. Existing ARM64 backend and public API
tests passed. Fifteen paired Darwin cohort samples measured 0.29% higher
compile and 0.31% higher peak-RSS geometric means; native sizes matched. The
prototype was removed before byte-image, exhaustive mutation-path and broader
correctness qualification. Raw samples are `wago-local-union-148.jsonl`.

A temporary Go overlay batched 117 simple ARM64 environment-flag reads in a
table-driven initializer. ARM64 backend and public API tests passed with default
environment settings. The generated package initializer plus table loop was
about 4.4 KiB smaller in the Darwin probe binary. Fifteen paired Darwin cohort
samples measured 0.31% lower compile and 0.19% lower peak-RSS geometric means;
native code sizes matched. Those differences do not justify changing 68 source
files or establish preservation of every flag's initialization-order behavior.
The overlay was not applied or qualified with nondefault environments or byte
parity. Raw samples and overlay generator are `wago-init-batch-148.jsonl` and
`wago-init-overlay.py`.

A Linux ARM64 Go 1.27.1 CPU profile of one million repeated tiny-module public
compiles attributed 42.9% cumulatively to ARM64 module compilation and 12.9%
to freezing the execution snapshot; these include children and are not
additive. Allocation and GC were prominent in the repeated-run profile. This
is a hotspot guide, not fresh-process latency or RSS. The profile is
`wago-tiny-linux.cpu`.

A bounded ARM64 snapshot prototype placed small entry, signature and value-type
arrays in the private snapshot owner, charging unused inline capacity to the
existing metadata budget. Runtime and public API tests, including snapshot
mutation and budget checks, passed. Fifteen paired Darwin cohort samples
measured 0.12% higher compile and 0.66% higher peak-RSS geometric means; native
sizes matched. The larger retained owner did not demonstrate a cohort benefit,
so the prototype was discarded before byte-image and broader qualification.
Raw samples are `wago-small-snapshot-148.jsonl`.

### Type-descriptor snapshot count handoff (rejected)

The snapshot quota pass already visits each defined type. A probe carried its
nested supertype, value type, and field counts into the packed metadata clone,
removing that clone's separate count walk while retaining the existing quota and
copy semantics. API and ARM64 backend tests passed. In 15 paired fresh-process
Darwin ARM64 measurements on all 148 local corpus artifacts, candidate/current
geometric mean compile ratio was 0.9947 and RSS ratio was 1.0012; arithmetic
mean compile was 401.4 vs 400.8 microseconds and RSS was 8.669 vs 8.658 MiB.
All native image hashes matched. These small mixed differences do not establish a
worthwhile improvement, so the added plumbing was discarded. Raw measurements:
`/tmp/wago-type-count-148.jsonl`; Go 1.27.1, `GOMAXPROCS=16`, one
function worker, AC power.

### Go scheduler footprint on the same binary

Fifteen alternating fresh-process pairs on the 148 hash-verified artifacts used
identical candidate binaries and one function worker, changing only
`GOMAXPROCS` from 16 to 1. Per-workload median compile-time ratios had a
geometric mean of 0.9983; peak-RSS ratios had a geometric mean of 0.9340.
Arithmetic mean workload-median RSS was 8.652 MiB at 16 and 8.081 MiB at 1.
This is a process-configuration diagnostic, not a main-versus-branch improvement
or a solution for library callers: changing a process-global runtime setting
inside Wago would affect unrelated application goroutines. It also remains
above the target. The public probe included input and caller overhead, used Go
1.27.1 on Darwin ARM64 with AC power, and held the shared lock. Raw samples:
`/tmp/wago-procs-148.jsonl`.

### Empty-import count fast path (rejected)

A probe let `ImportedFuncCount` return zero inline for a module with no
imports, avoiding the general import-count call visible in the repeated tiny
compile profile. Wasm validator, ARM64 backend and public API tests passed.
Fifteen alternating fresh-process pairs on the 148 artifacts, with Go 1.27.1,
`GOMAXPROCS=1` and one function worker, measured candidate/current geometric
ratios of 1.0039 for compile time and 1.0074 for peak RSS. Arithmetic mean
workload-median compile times were 403.3 versus 402.2 microseconds. The
candidate was discarded before native-image and execution qualification.
Raw samples: `/tmp/wago-import-count-148.jsonl`.

### Validation-handoff shape census

A source-shape census decoded and validated all 148 hash-verified local
artifacts, then used the existing validation flags to exclude control flow,
calls, memory, tables, globals, exceptions, GC and threads. Of 833 local
functions (715,319 body bytes), 323 functions met that straight-line condition,
but they contained only 2,543 bytes (0.36% of body bytes). Twelve functions
(54 bytes) also had no local access; one was an empty expression. This is a
static byte census, not a timing profile, and the predicate alone does not
prove that existing backend hints can be reconstructed: SIMD, reference and
other operations still need their exact handling. It shows that a narrow
straight-line handoff has little byte-scan coverage. Looking at workloads
individually, 137 of 148 have no such functions, and the arithmetic mean of
per-workload straight-line byte shares is 2.51% (median zero). Function and
byte shares are not timing ceilings: fixed per-function cost and actual
workload compile times differ. A useful larger handoff must cover control flow,
local writes and effects, while preserving existing loop and allocation
decisions. Raw counts and temporary driver are
`/tmp/wago-shape-census.txt` and `/tmp/wago-shape-census.go`.

### Single-memory-operation bounds handoff (rejected)

A conservative ARM64 probe reused the existing function memory-operation count
to skip bounds-range lookahead for call-free functions with exactly one memory
operation and no custom instructions. The ordinary current-access bounds check
remained in place. ARM64 backend and public API tests passed. Fifteen paired
fresh-process samples across the 148 artifacts, with Go 1.27.1, `GOMAXPROCS=1`
and one worker, gave candidate/current geometric ratios 0.9982 for compile and
1.0000 for RSS. Arithmetic workload-median compile means were 397.1 versus
396.8 microseconds. The extra function state was discarded; byte-image and
broader correctness qualification were not attempted. Raw samples:
`/tmp/wago-single-memory-148.jsonl`.

### Loop-write hint handoff (rejected prototype)

A serial ARM64 prototype recorded bounded local-write masks for simple loops
while scanning existing function hints, then reused them in place of the
lowering-time loop scan when no scoped-constant details were needed. It fell
back for calls, unsupported instructions, deep loops, wide locals, and inlined
bodies. This exercised nested loop propagation but did not implement the
parallel hint path: the backend suite reported two serial/parallel sidecar
parity failures, while the public API suites passed. It was not fully
correctness-qualified.

In 15 paired Darwin ARM64 fresh-process samples over the 148 artifacts, Go
1.27.1 with `GOMAXPROCS=1` and one function worker, candidate/current geometric
ratios were 1.0161 for compile and 1.0077 for RSS; arithmetic mean workload
median compile was 400.5 versus 395.4 microseconds. Native code sizes matched,
which does not establish byte identity. The additional per-instruction work
and retained sidecar did not pay for this limited coverage, so the prototype
was removed rather than completing its parallel path. Raw samples and patch:
`/tmp/wago-loop-handoff-148.jsonl`, `/tmp/wago-loop-handoff.patch`.

A follow-up prototype removed the preceding loop probe's per-instruction
eligibility check. It updated write masks at local assignments and loop
boundaries, reused the hint scanner's call tracking, and conservatively fell
back when a function mutated tables or used memory.grow. It still had only a
serial sidecar and was not correctness-qualified. Fifteen paired Darwin ARM64
fresh-process cohort samples with Go 1.27.1, `GOMAXPROCS=1` and one worker
measured candidate/current geometric ratios of 1.0084 for compile and 1.0077
for peak RSS. Arithmetic mean workload-median compile was 389.8 versus 390.2
microseconds; native sizes matched. These results do not justify retaining the
sidecar. Raw samples and patch: `/tmp/wago-loop-sparse-148.jsonl` and
`/tmp/wago-loop-handoff-sparse.patch`.

### Darwin live mapping attribution for tiny compile

A diagnostic built one Go 1.27.1 public-compile probe that could pause either
immediately before or immediately after compiling the same tiny-add artifact.
Separate fresh processes used the same binary, `GOMAXPROCS=1`, one function
worker, and the shared lock. One `vmmap -wide -noCoalesce` snapshot per phase
reported the executable's resident `__TEXT` at 2,064 KiB before and 3,632 KiB
after compile. Total resident untagged regions were 1,056 and 1,168 KiB;
Darwin physical footprint was 3,361 and 3,473 KiB. These are single snapshots,
not a matched peak measurement or a complete causal attribution. `vmmap`
physical footprint, process RSS and its sum of shared mapping residency are
different accounting measures: the 3.4 MiB footprint must not be substituted
for the benchmark's approximately 8 MiB peak RSS. The result suggests that
faulted executable pages are a meaningful part of the fresh-process RSS for
small bodies, alongside writable compiler and runtime state. Raw snapshots and
temporary driver are `/tmp/wago-vmmap-{before,after}.txt` and
`/tmp/wago-rss-matched.go`.

### Staged tiny-compile resident text attribution

A temporary overlay paused the same public compile probe at named boundaries,
then `vmmap` sampled separate fresh processes compiling tiny-add. Go 1.27.1,
`GOMAXPROCS=1`, one function worker; each capture used the shared lock. In the
first instrumented binary, resident executable `__TEXT` was 2,080 KiB before
compile, 2,208 after decode, 2,320 after validation, 3,360 after the ARM64
backend, 3,504 after metadata construction, and 3,520 after publication. A
second instrumented binary reported 2,064 KiB before compile, 2,672 after
backend hints, 2,752 before compiling its first function, 3,088 just after that
function, and 3,344 after the backend. Tiny-add contains two local functions.

These are one live snapshot per phase from separate processes, not peak RSS,
timing, or an additive accounting of allocator costs. Instrumentation can
change code layout and page residency. They direct attention to function setup
and emission as well as hinting; they do not establish an optimization ceiling
or a main-versus-branch change. The overlays, driver and captures are
`/tmp/wago-stage-rss*`, `/tmp/wago-stage-*.vmmap`, and
`/tmp/wago-bstage-*.vmmap`.

### Outlined import-specific function setup (rejected)

An ARM64 probe moved the guarded host-import dispatch-cache setup out of the
common function compiler into a non-inlined helper, without changing its
admission checks. ARM64 backend and public API tests passed. The common Go
function's machine code shrank from 24,576 to 22,864 bytes, and the helper was
1,360 bytes. In 15 paired Darwin ARM64 fresh-process samples across the 148
artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, candidate/current
geometric ratios were 1.0027 for compile and 1.0058 for RSS. Arithmetic mean
workload-median compile was 385.2 versus 384.4 microseconds; native sizes
matched. The result does not establish a benefit from outlining and the change
was discarded before native byte-image and broader correctness qualification.
Raw samples and patch: `/tmp/wago-outline-import-148.jsonl`,
`/tmp/wago-outline-import.patch`.

### Fused local type and home construction

ARM64 function setup now fills the existing local-type and stack-home tables in
one pass, converting each declared-local run's type once. The same slot layout
is constructed before the existing local-address proof. Two 15-pair Darwin
ARM64 fresh-process comparisons against the preceding branch, with Go 1.27.1,
`GOMAXPROCS=1` and one function worker, gave candidate/current compile
geometric ratios of 0.9975 and 0.9938; RSS ratios were 1.0000 in both. These
small timing changes are susceptible to noise and do not meet the overall
performance target. Native image hashes and sizes matched the preceding branch
for all 148 local artifacts and the giant live-prefix fixture.

ARM64 backend and public API tests, ARM64 `wago_regalloccheck` tests, and the
`src/wago` and public API race suites passed. A TinyGo 0.41.1 build using Go
1.25.8 completed without warnings and compiled the tiny-add smoke artifact;
this does not establish full TinyGo execution parity. Raw captures are
`/tmp/wago-local-homes-fused{,-repeat}-148.jsonl`; parity driver is
`/tmp/wago-local-homes-parity.py`.

### Reusable interval and float-constant workspace (rejected)

An ARM64 probe moved the 256-byte interval-owner array and 120-byte float
constant backing from the per-function reset object into the reusable worker
scratch, initializing each on use. ARM64 backend and public API tests passed.
Two 15-pair Darwin ARM64 fresh-process comparisons against the fused-local-home
branch, Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave candidate/current
compile geometric ratios of 0.9957 and 1.0000; RSS ratios were 0.9999 and
0.9996. Native sizes matched. The small, inconsistent result did not justify
the extra indirection and lifetime handling; the probe was discarded before
native byte-image or broader qualification. Raw captures and patch are
`/tmp/wago-reuse-workspace{,-repeat}-148.jsonl` and
`/tmp/wago-reuse-workspace.patch`.

### Packed small-module hint allocation (rejected)

An ARM64 prototype grouped pointer-free hint headers and their numeric score,
last-get and event side arrays into one allocation for modules of one to eight
functions, using a temporary header array during sizing. ARM64 backend and public
API tests passed. In 15 paired Darwin ARM64 fresh-process samples across the
148 artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, candidate/current
geometric ratios were 1.0008 for compile and 1.0041 for RSS. Arithmetic mean
workload-median compile was 399.4 versus 397.6 microseconds; native sizes
matched. The small mixed result does not justify the added unsafe representation
or its invariant burden, so the prototype was discarded before byte-image,
allocation-count and broader correctness qualification. Raw samples and patch:
`/tmp/wago-packed-hints-148.jsonl`, `/tmp/wago-packed-hints.patch`.

### Exact-main refresh after fused local setup

Remote main was rechecked as `266b67c7b947b363c04802c3500a10646dd22984`.
Fifteen paired fresh-process samples across the 148 hash-verified local
artifacts compared that main probe with the branch including fused local setup,
both Go 1.27.1 on Darwin ARM64, `GOMAXPROCS=1`, one function worker and AC
power under the shared host lock. Candidate/main per-workload median ratios
were 0.9822 geometric and 0.9828 arithmetic for cold compile, and 0.9988 by
both means for peak RSS. Arithmetic means of workload-median compile times
were 394.2 versus 412.9 microseconds; mean peak RSS was 8.081 versus 8.091
MiB. Native sizes matched, but this measurement did not compare bytes or run
execution oracles. The targets remain unmet. Raw capture:
`/tmp/wago-current-v-main-procs1-148.jsonl`.

### Two-byte immediate decoder (rejected)

An ARM64-only probe added checked two-byte fast paths for signed and unsigned
32-bit immediates in the backend byte reader; longer and incomplete encodings
kept the existing decoder. Wasm validator, ARM64 backend and public API tests
passed. Fifteen paired Darwin ARM64 fresh-process samples across 148 artifacts
with Go 1.27.1, `GOMAXPROCS=1` and one worker measured candidate/current
geometric ratios of 0.9989 for compile and 1.0021 for RSS. Arithmetic mean
workload-median compile was 386.2 versus 388.8 microseconds; native sizes
matched. This result does not establish a benefit sufficient to justify a new
decoder path. The prototype was discarded before exhaustive malformed-input,
byte-image and broader qualification. Raw samples and patch:
`/tmp/wago-two-byte-leb-148.jsonl`, `/tmp/wago-two-byte-leb.patch`.

### Compiler-private snapshot sharing (rejected)

A prototype shared freshly compiled, private import-signature and passive
element arrays with the ARM64 execution snapshot, while continuing to charge
them to the snapshot quota and retaining copies for non-compiler snapshots.
ARM64 backend and public API tests passed. Fifteen paired Darwin ARM64
fresh-process samples across 148 artifacts, Go 1.27.1 with `GOMAXPROCS=1`
and one worker, gave candidate/current geometric ratios of 0.9966 for compile
and 1.0004 for RSS. Arithmetic mean workload-median compile was 394.7 versus
395.9 microseconds; native sizes matched. This small change does not justify a
second ownership policy without stronger evidence, so the prototype was
discarded before dedicated ownership-mutation, native byte-image and broader
qualification. Raw samples and patch: `/tmp/wago-private-snapshot-148.jsonl`,
`/tmp/wago-private-snapshot.patch`.

### Page-level residency attribution attempts

Two temporary Darwin diagnostics queried every executable text page before and
after compiling tiny-add in the same process: one used `mincore`, the other
`mach_vm_page_query` and its low-byte disposition flags. Neither reported a
changed page, despite the separate `vmmap` process snapshots above showing a
substantial change in resident text. Their page state therefore cannot be used
as a per-process resident-page attribution in this setup; cache residency or
other accounting differences may explain the discrepancy, but were not proven.
These cgo diagnostic programs are not part of Wago or the production design.
They are `/tmp/wago-text-pages{,-mach,-flags}.go`, with corresponding `.out`
files; the shared lock covered each build and capture.

### Decoder-pool control

A build overlay disabled ARM64 compiler decoder-scratch retention while keeping
the same decoder and validation path. In 15 paired Darwin ARM64 fresh-process
samples across 148 artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker,
candidate/current geometric ratios were 0.9917 for compile and 1.0051 for RSS;
arithmetic mean workload-median compile was 392.2 versus 390.5 microseconds.
Native sizes matched. Disabling the pool also removes reuse for repeated
compiles, which this fresh-process measurement does not assess. The mixed
result does not justify changing the pooling policy; the overlay was not
correctness-qualified. Raw samples and overlay are
`/tmp/wago-no-decode-pool-148.jsonl` and `/tmp/wago-no-decode-pool.json`.

### Combined native-pair inventory (rejected)

An ARM64 finalizer prototype recorded branch-fold and adjacent store/load sites
in one bounded inventory during the existing branch-target scan. It applied the
existing rewrite checks to recorded sites and retained the original full scans
on overflow. ARM64 backend and public API tests passed. Fifteen paired Darwin
ARM64 fresh-process samples across 148 artifacts with Go 1.27.1, `GOMAXPROCS=1`
and one worker measured candidate/current geometric ratios of 1.0164 for
compile and 1.0074 for RSS. Arithmetic mean workload-median compile was 394.6
versus 392.6 microseconds; native sizes matched. The inventory overhead was not
justified, so the prototype was discarded before byte-image, overflow-specific
and broader correctness qualification. Raw samples and patch:
`/tmp/wago-combined-pairs-148.jsonl`, `/tmp/wago-combined-pairs.patch`.

### Shared module function-compilation context (rejected)

An ARM64 prototype assembled an immutable module context once and passed it
to each function compilation and retry, replacing the long list of repeated
module-level arguments. Worker-owned register and emission state remained
separate. ARM64 backend and public API tests passed. Two 15-pair Darwin ARM64
fresh-process comparisons across 148 artifacts, Go 1.27.1 with `GOMAXPROCS=1`
and one worker, measured candidate/current compile geometric ratios of 0.9956
in both runs and RSS ratios of 1.0046 in both. Native sizes matched. Go escape
analysis kept the serial context off the heap; the parallel context escaped to
the worker closure. The source of the RSS difference was not established. The
added internal API and repeatable memory increase did not justify this small
compile change, so the prototype was discarded before byte-image and broader
qualification. Captures, patch and escape output:
`/tmp/wago-function-context{,-repeat}-148.jsonl`,
`/tmp/wago-function-context.patch`, `/tmp/wago-function-context-escape.log`.

### Hot backend function layout probe (not retained)

An overlay grouped 15 existing backend pipeline functions into one Go source
file without changing their bodies. Native image hashes and sizes matched the
prior build for 148 cohort artifacts and the giant-body fixture. Two 15-pair
Darwin ARM64 fresh-process runs over the 148 artifacts with Go 1.27.1,
`GOMAXPROCS=1`, and one worker measured candidate/current geometric compile
ratios of 0.9868 and 0.9901, and peak RSS ratios of 1.0006 and 1.0006.
Two Linux ARM64 nine-pair runs measured compile ratios of 0.9849 and 0.9755;
synchronized post-compile high-water RSS ratios were 0.9665 and 0.9958. The
Linux RSS readings are diagnostic, not independently sampled instantaneous
peaks, and are sensitive to host huge-page accounting. The source reshuffle
was not retained: it mixes backend responsibilities, its memory result is
platform-dependent, and it does not address the requested magnitude of savings.
The experimental overlay and raw captures are `/tmp/wago-backend-pipeline.json`,
`/tmp/wago-backend-pipeline{,-repeat}-148.jsonl`, and
`/tmp/wago-grouped-linux{,-repeat}-148.jsonl`.

### Current branch versus rebuilt exact-main native images

The public compile probe was rebuilt from an archive of exact main commit
`266b67c7b947b363c04802c3500a10646dd22984` and independently from branch
commit `e0d25491d96c3a36eacaee86066bba50178acbdb`, both with Go 1.27.1 on
Darwin ARM64 and one function worker. SHA-256 and length of each generated
native image matched for all 148 recorded cohort artifacts and the giant-body
fixture. The shared host lock covered the builds and comparison. This confirms
byte-image parity for these cases; it does not compare all metadata, exercise
result oracles, or prove execution-time parity across the full cohort.

### Guarded dynamic-host type scan (rejected)

An ARM64 overlay skipped the parameter, result and local-type eligibility scans
for the dynamic host-call fast path once its other checks had ruled that path
out. It also stopped those scans at the first ineligible type. Fifteen paired
fresh-process samples on all 148 recorded artifacts, Darwin ARM64 Go 1.27.1,
`GOMAXPROCS=1` and one function worker, gave candidate/current geometric ratios
of 0.9992 for compile and 1.0035 for peak RSS. This did not show a useful gain,
so the overlay was discarded before native-image and correctness qualification.
Raw samples and overlay: `/tmp/wago-hosttype-gate-148.jsonl` and
`/tmp/wago-hosttype-gate.json`.

### Lean Darwin caller versus exact main

A smaller public-API caller reads each artifact and times `Compile`, then prints
only compile nanoseconds and native size. Unlike the original probe, it does
not link JSON or SHA-256; the driver verifies each artifact's recorded hash
before launching either binary. Both binaries were rebuilt with Go 1.27.1:
main from `266b67c7b947b363c04802c3500a10646dd22984` and the branch at
`9de94573c`. With `GOMAXPROCS=1`, one function worker, AC power and the shared
host lock, two runs of 15 alternating fresh-process pairs over all 148
artifacts gave candidate/main geometric ratios of 1.0058 and 1.0036 for
compile time, and 0.9961 and 0.9956 for `/usr/bin/time -l` peak RSS. Mean
workload-median RSS was 6.925 and 6.924 MiB for main versus 6.899 and 6.894
MiB for the branch; arithmetic mean compile times were 389 and 398 microseconds
for main versus 380 and 389 microseconds for the branch. Native sizes matched.

The lean caller has different linked code and layout from the original probe;
their measurements are not interchangeable or a causal isolation of hashing.
The lean result remains above the 4–5 MiB target, and its geometric compile
ratio differs in direction from the JSON caller's earlier result. Neither
harness establishes the requested 30% compile or 31% RSS improvement. Probe,
driver, and raw samples: `/tmp/wago-darwin-lean-probe.go`,
`/tmp/wago-darwin-lean-compare.py`, and
`/tmp/wago-darwin-lean-v-main{,-repeat}-148.jsonl`.

### Bounded inline-call handoff census

A bytecode census decoded and validated the 148 recorded cohort artifacts, then
counted ordinary direct-call sites and distinct targets in each function. Of
833 functions containing 715,319 body bytes, 251 functions contained at
least one ordinary direct call and accounted for 529,797 body bytes. Of those,
209 functions with 243,555 bytes used at most four distinct ordinary-call
targets; limiting instead to four call sites covered 145 functions and 103,160
bytes. CoreMark had 3/3 call-containing functions within the four-distinct
bound; yyjson had 8/9 and PCRE2 had 27/30.

The existing hint scan sees direct calls and their loop depth; later inline
planning walks caller bytecode again. These counts motivate testing a bounded,
source-ordered distinct-target handoff with an overflow fallback. The census
does not establish how many calls actually qualify for inline planning, how
much time a handoff saves, or whether its bookkeeping outweighs the saved walk.
It includes distinct imported and local targets, and makes no execution or RSS
claim. Drivers and output: `/tmp/wago-inline-{site,unique}-census.go` and
`/tmp/wago-inline-{site,unique}-census.txt`. The shared host lock covered both
builds and censuses.

### Bounded inline-call handoff prototype (rejected)

A serial ARM64 overlay stored up to four distinct ordinary-call targets in
source order while gathering existing function hints, with a per-target loop
bit and fallback to the existing inline-plan body walk on overflow or missing
summaries. It retained tail-transfer information for the all-calls-inline proof.
The new fixed sidecar was allocated per function; the parallel hint path was
not implemented. Public API suites passed and 149 native image hashes matched
the branch, including the giant fixture. Two backend serial/parallel sidecar
parity tests failed because the new sidecar was absent from the parallel path;
the prototype was not otherwise fully correctness-qualified.

Fifteen paired Darwin ARM64 fresh-process samples on the 148-artifact cohort,
Go 1.27.1, `GOMAXPROCS=1` and one function worker, gave candidate/current
geometric ratios of 1.0046 for compile and 1.0058 for peak RSS. PCRE2 and
yyjson compile medians were 1.018 and 1.016 times the baseline in that sample.
The bookkeeping and dense storage did not demonstrate a worthwhile gain; the
overlay was discarded before implementing parallel support or focused proof
and overflow tests. Overlay generator and raw samples:
`/tmp/wago-inline-handoff-overlay.py` and `/tmp/wago-inline-handoff-148.jsonl`.

### Sparse large-body inline-call handoff (rejected)

A follow-up ARM64 overlay stored summaries only for byte-backed functions of
at least 1,024 bytes, with up to 16 distinct ordinary targets and a per-target
loop mask. Smaller functions and overflowing or missing summaries used the
existing body walk. This serial-only prototype used a sparse ordered sidecar
and did not implement the parallel hint path.

Fifteen paired fresh-process Darwin ARM64 samples across the 148 artifacts,
Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave candidate/current geometric
ratios of 1.0044 for compile and 1.0078 for peak RSS. The PCRE2 compile median
was 1.009 times baseline; yyjson was 0.995 and CoreMark 1.004. Native sizes
matched, but byte hashes, serial/parallel parity, and execution correctness were
not qualified. The result does not justify the extra sidecar and scan-time
bookkeeping, so the overlay was discarded. Generator and raw samples:
`/tmp/wago-inline-sparse-overlay.py` and `/tmp/wago-inline-sparse-148.jsonl`.

### Current execution versus rebuilt exact main

The same wasm.fyi Wago adapter source was rebuilt with Go 1.27.1 against an
archive of main `266b67c7b947b363c04802c3500a10646dd22984` and branch
`a1934f589`. A paired Darwin ARM64 run used 148 hash-verified contracts,
`GOMAXPROCS=1`, five fresh launches per variant, three warmups and nine timed
samples per launch. Every result oracle passed on both variants. The
candidate/main steady-time ratio was 1.0004 geometrically and 1.0013
arithmetically across per-workload ratios. The five-launch confidence intervals
are imprecise, especially for very short workloads.

Eight outliers were repeated with 30 paired launches and 30 timed samples per
launch. Candidate/main ratios were tiny add 1.037, modular arithmetic 1.006,
PCRE2 1.005, image resize 1.007, vision dilation 1.001, linear regression
1.000, AES 0.994, and Wasm-to-host call 1.010; all bootstrap intervals
included parity and all result oracles passed. This narrows those outliers,
not every possible workload or configuration. The shared host lock covered
builds and runs; the Mac was on AC power, and load averages were 2.93/3.78/3.65
at the full sweep start and 2.67/3.68/3.62 at its end, so it was not an idle
host. Full receipts, audits and per-launch samples are
`/tmp/wago-current-v-main-exec-20261206/` and
`/tmp/wago-current-v-main-exec-outliers-20261206/`.

### Outlined opcode-dispatch probes (rejected)

Two ARM64 overlays moved existing opcode cases out of `emitPlainStep` into a
non-inlined dispatcher without intentionally changing lowering. The broader
split moved floating-point and reference/extended cases; two 15-pair Darwin
ARM64 fresh-process runs over the 148 artifacts, Go 1.27.1, `GOMAXPROCS=1`,
one worker, gave candidate/current geometric compile ratios of 0.9864 and
0.9922 and peak-RSS ratios of 1.0019 and 1.0021. PCRE2 compile medians were
1.013 and 1.016 times baseline. The narrower split moved only reference and
extended cases; its two runs gave compile ratios of 0.9948 and 0.9925 and RSS
ratios of 0.9996 and 1.0001. Tiny-add compile medians were 1.035 and 1.015
times baseline in those runs. Native sizes matched; native-byte parity and
correctness tests were not run.

The gains are small and susceptible to host-code layout, the broader split
increased RSS, and the narrower split regressed tiny add in both samples. The
extra dispatcher was not retained. Raw samples and overlays:
`/tmp/wago-outline-{extended,ref}{,-repeat}-148.jsonl` and
`/tmp/wago-outline-{extended,ref}.json`.

### Zero-local-call inline planner gate (rejected)

An ARM64 overlay used the existing local direct-call relocation count to skip
inline-callee planning for byte-backed functions with no local direct calls,
while preserving the old path for AST-backed bodies. On 15 paired fresh-process
Darwin ARM64 samples across the 148 artifacts with Go 1.27.1, `GOMAXPROCS=1`
and one worker, candidate/current geometric ratios were 0.9991 for compile and
0.9998 for peak RSS. Native sizes matched. The gate did not show a meaningful
cohort benefit and was discarded before native-byte, AST fallback and
correctness qualification. Raw samples and overlay:
`/tmp/wago-inline-zero-call-148.jsonl` and `/tmp/wago-inline-zero-call.json`.

### Buffered medium-function emission (rejected)

A serial ARM64 overlay emitted each function into reusable heap scratch for
modules with at least 16 functions and 64 KiB–1 MiB of source bodies, then
copied each completed function to the existing private code image. The
existing streamed large-image path and other modules kept their prior policy.
In 15 paired fresh-process Darwin ARM64 samples across the 148 artifacts, Go
1.27.1 with `GOMAXPROCS=1` and one worker, candidate/current geometric ratios
were 0.9974 for compile and 1.0052 for peak RSS. PCRE2 compile time rose 2.2%
and peak RSS 13.3%; yyjson compile rose 0.4% and peak RSS 7.3%. Native sizes
matched, but byte-image and correctness tests were not run. The added live
scratch and copy did not pay off, so the overlay was discarded. Overlay and
samples: `/tmp/wago-medium-func-buffer.json` and
`/tmp/wago-medium-func-buffer-148.jsonl`.

### Lean caller pre-compile RSS floor

The lean Darwin caller was rebuilt with a runtime switch that exits immediately
before `Compile`, after reading the same input and creating the same runtime
configuration. Fifteen alternating fresh-process pairs for each of the 148
hash-verified artifacts used the identical binary, Go 1.27.1, `GOMAXPROCS=1`,
one configured function worker and `/usr/bin/time -l`; the shared lock covered
the run. Mean workload-median peak RSS was 5.225 MiB before compile and
6.895 MiB after compile. Tiny add measured 5.203 versus 6.469 MiB; PCRE2
measured 5.531 versus 8.375 MiB.

For comparison, 31% below the lean exact-main mean of approximately 6.925 MiB
would be 4.778 MiB. The before-compile number already exceeds that value for
this linked caller, so reducing compiler scratch alone cannot meet that target
without also changing its fixed pre-compile footprint or the measurement's
caller. This is not a universal Go-process floor or an assertion about another
caller, operating system, or binary layout. Probe, driver and samples:
`/tmp/wago-darwin-lean-floor.go`, `/tmp/wago-darwin-lean-floor.py`, and
`/tmp/wago-darwin-lean-floor-148.jsonl`.

### Optional JSON dependency footprint diagnostic

A non-production copy of exact main replaced its `encoding/json` uses in the
plugin, provider-catalog and profile configuration paths and `jsonstrict` with
stubs. The stubs do not implement those features, so this binary is not a
candidate and cannot establish behavior or execution parity. The compiler's
ordinary lean probe was built against this copy and against unmodified exact
main. The executable's JSON initialization symbols were absent in the stub
build; its file size was 9,537,634 versus 9,734,082 bytes.

Nine paired fresh-process samples over all 148 hash-verified artifacts, Darwin
ARM64 Go 1.27.1, `GOMAXPROCS=1`, one worker and the shared lock, measured mean
workload-median pre-compile peak RSS of 5,432,514 bytes with stubs versus
5,537,460 with standard JSON. Post-compile peak RSS was 7,197,336 versus
7,261,765 bytes; the corresponding geometric ratio was 0.9911. Compile-time
geometric ratio was 1.0183, and native sizes matched. These linked binaries
have different code layout and initialization; the result is not an isolated
causal measurement of JSON alone. Even the deliberately broken diagnostic
does not expose a reduction near the requested RSS target. Its source copy,
driver, and samples are `/tmp/wago-jsonstub-src/`,
`/tmp/wago-jsonstub-compare.py`, and `/tmp/wago-jsonstub-148.jsonl`.

### Validation instruction-observer cost diagnostic

An ARM64 build overlay added a non-inlined no-op call on the byte-backed
validator's analysis-enabled instruction path and inside its scalar-run loop.
Disassembly confirmed the call remained in the scalar loop. The probe does not
collect or hand off facts: run-boundary instructions may invoke it more than
once, invalid instructions can invoke it before rejection, and other validator
paths were not instrumented. It is therefore a rough dispatch-cost diagnostic,
not a correct observer API or a lower bound for every fused design.

Two 15-pair Darwin ARM64 fresh-process runs across the 148 artifacts, Go
1.27.1, `GOMAXPROCS=1` and one worker, measured candidate/current geometric
compile ratios of 1.0225 and 1.0188 and peak-RSS ratios of 1.0091 and 1.0093.
Native sizes matched; native hashes and correctness were not qualified. The
empty out-of-line call and changed binary layout have measurable cost before
any hint work is added. A validation-to-hint integration should therefore test
an inlined or batched representation rather than assuming an out-of-line call
per instruction is free. Raw samples and overlay:
`/tmp/wago-validation-probe{,-repeat}-148.jsonl` and
`/tmp/wago-validation-probe.json`.

### Forced compact-native policy diagnostic

An ARM64 overlay forced the existing compact-native policy for all modules; no
new optimizer was added. In 15 paired fresh-process Darwin ARM64 samples over
148 hash-verified artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker,
candidate/current geometric ratios were 1.0113 for compile time, 1.0053 for
peak RSS, and 0.9008 for native byte size. PCRE2 compiled 4.2% slower while
its native image was 4.7% smaller in this sample. This policy changes lowering
and disables some speed-oriented recipes; execution and native-byte parity
were not tested. Smaller native images did not reduce compile-process peak RSS
here, and the policy was not retained. Overlay and samples:
`/tmp/wago-compact-native-all.json` and `/tmp/wago-compact-native-all-148.jsonl`.

### Reference-token random dependency diagnostic

A non-production ARM64 overlay replaced `randomNonzeroUint64` with a constant,
removing its `crypto/rand` import. This deliberately breaks reference-token
uniqueness and is not a candidate. The purpose was only to test whether that
compile-unrelated dependency explained fixed process RSS. The linked diagnostic
binary was 256 bytes smaller than the matched lean probe.

Nine paired fresh-process Darwin ARM64 samples across the 148 hash-verified
artifacts, Go 1.27.1, `GOMAXPROCS=1`, one configured worker and the shared
lock, measured pre-compile peak RSS geometric ratio 1.0001 and post-compile
ratio 1.0000 versus the normal build. Compile-time ratio was 0.9971; native
sizes matched. Code layout and startup can differ between builds, and the
broken diagnostic was not correctness-qualified. No production change was
made. Overlay and raw samples: `/tmp/wago-random-stub.json` and
`/tmp/wago-random-stub-148.jsonl`.

### Function type-key cache collision census

A static census decoded the 148 recorded artifacts and replayed their imported
and local function type indices through direct-mapped caches of 32, 64, 128,
and 256 entries. Each size produced 298 misses across the cohort; the modeled
32-entry cache therefore had no replacement misses that larger sizes removed.
CoreMark had one miss for seven functions, yyjson 11 for 19, and PCRE2 15 for
61. This model ignores the real cache's zero-key sentinel and does not time
hashing, validation, or cross-phase reuse. It does not rule out benefit on
other modules, but enlarging this cache cannot explain the named cohort's
performance gap. The driver and output are `/tmp/wago-type-cache-census.go`
and `/tmp/wago-type-cache-census.txt`; the shared host lock covered the build
and census.

### Current PCRE2 allocation refresh

A fresh Go 1.27.1 Darwin ARM64 `MemProfileRate=1` capture of one public PCRE2
compile on branch `966c8f96c`, `GOMAXPROCS=1` and one worker, reported 659.56
KiB total profiled allocation including the 304 KiB input read. The largest
compiler sites were validator control frames (47.53 KiB), backend control
frames (42.05 KiB), backend merge records (37.62 KiB), and merge overflow
sidecars (20.31 KiB). This matches the prior order of magnitude after the merge
scratch changes. Allocation profiling perturbs execution, omits mapped memory,
and does not measure peak RSS; it cannot explain the multi-MiB process gap.
The shared lock covered the build and capture. Raw profile:
`/tmp/wago-current-pcre-alloc.pprof`.

### Shared loop local-type proof (rejected)

An ARM64 overlay cached the all-i32 local-type check shared by the dot,
min-plus and absolute-reduction loop recognizers, recomputing if inline-local
storage changed length. Two 15-pair Darwin ARM64 fresh-process runs over the
148 artifacts, Go 1.27.1, `GOMAXPROCS=1` and one worker, gave candidate/current
geometric compile ratios of 0.9920 and 0.9915, and peak-RSS ratios of 1.0019
and 1.0023. Native sizes matched, but byte parity, mutation-specific tests and
broader correctness were not qualified. The small compile result came with a
repeatable memory increase and extra per-function state, so the prototype was
not retained. Overlay and samples: `/tmp/wago-loop-i32-cache.json` and
`/tmp/wago-loop-i32-cache{,-repeat}-148.jsonl`.

A follow-up packed the shared loop local-type proof and its length sentinel into
one uint16, falling back to rescanning for lengths outside that representation.
Fifteen paired Darwin ARM64 cohort samples measured candidate/current geometric
ratios of 1.0106 for compile and 1.0016 for peak RSS; native sizes matched.
The packed form was discarded before correctness or byte-image qualification.
Raw samples and overlay: `/tmp/wago-loop-i32-packed-148.jsonl` and
`/tmp/wago-loop-i32-packed.json`.

### Loop-boundary shared local-type proof (rejected)

A follow-up ARM64 overlay checked the common dot, min-plus and absolute
reduction local-type condition once at the loop boundary, then passed control to
the existing recognizers in their original order. It retained no per-function
proof cache. Two 15-pair Darwin ARM64 fresh-process runs across 148 artifacts,
Go 1.27.1 with `GOMAXPROCS=1` and one worker, produced candidate/current
geometric compile ratios of 0.9951 and 0.9993 and RSS ratios of 1.0036 and
1.0032. A large initial CoreMark timing improvement did not repeat. Native
sizes matched; byte parity and correctness were not qualified. The mixed
compile result and repeatable RSS increase did not justify the change. Overlay
and captures: `/tmp/wago-loop-i32-local.json` and
`/tmp/wago-loop-i32-local{,-repeat}-148.jsonl`.

### Batched numeric hint scanning (rejected)

An ARM64 overlay consumed runs of immediate-free numeric opcodes inside the
existing hint scanner while preserving its immediate-free count, previous-op
state, and consecutive-addition hint. ARM64 backend and public API tests
passed. Fifteen paired fresh-process Darwin ARM64 samples across 148 artifacts,
Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave candidate/current geometric
ratios of 0.9944 for compile and 1.0018 for peak RSS. Native sizes matched;
byte-image, malformed-instruction and broader correctness qualification were
not completed. The small compile movement and higher RSS did not justify the
extra scan path, so the overlay was discarded. Generator, overlay and samples:
`/tmp/wago-hint-numeric-run-gen.py`, `/tmp/wago-hint-numeric-run.json`, and
`/tmp/wago-hint-numeric-run-148.jsonl`.

### Broad hot-code layout diagnostic (rejected)

A Go build overlay grouped 125 ARM64 backend functions selected from existing
repeated tiny and esbuild CPU profiles into one source file, moving declarations
from 23 files. Import aliases were reconciled in the temporary generated file;
no lowering algorithm was intentionally changed. Fifteen paired Darwin ARM64
fresh-process samples over the 148 artifacts, Go 1.27.1, `GOMAXPROCS=1` and
one worker, gave candidate/current geometric ratios of 0.9972 for compile and
1.0059 for peak RSS. Native sizes matched, but native hashes and correctness
were not qualified. This broader layout did not reduce RSS and was discarded.
The profile-driven generator, manually reconciled overlay, and raw samples are
`/tmp/wago-hot-large-gen.go`, `/tmp/wago-hot-large.json`, and
`/tmp/wago-hot-large-148.jsonl`.

### Committed Darwin harness main comparison

The committed `scripts/compilemem/darwin` probe was built with Go 1.27.1 from
the same source file against exact main `266b67c7b947b363c04802c3500a10646dd22984`
and branch `fefed06789d761d14e9c3b0f1ab41283317cbed9`. Fifteen paired
fresh-process runs across the 148 hash-verified artifacts used the committed
runner, one function worker, `GOMAXPROCS=1`, AC power and the shared lock.
The candidate/main geometric ratios were 0.9982 for compile and 1.0008 for
peak RSS. Arithmetic means of workload-median compile times were 392.8 and
381.2 microseconds; mean peak RSS was 6.913 and 6.919 MiB respectively. Native
sizes matched, which does not independently establish byte or execution parity.
The samples include revision labels and manifest and binary hashes:
`/tmp/wago-committed-probe-v-main-148.jsonl`. This lean caller's results should
not be mixed with the earlier JSON probe or interpreted as meeting the targets.

A follow-up numeric hint scanner overlay inspected the unread source slice and
advanced the reader once per run, rather than peeking and advancing per opcode.
ARM64 backend and public API tests passed. Fifteen paired fresh-process Darwin
ARM64 cohort samples, Go 1.27.1, `GOMAXPROCS=1` and one worker, gave
candidate/current geometric ratios of 1.0020 for compile and 1.0005 for RSS;
native sizes matched. The overlay was discarded before native-byte and
malformed-input qualification. Generator and samples:
`/tmp/wago-hint-slice-run-gen.py` and `/tmp/wago-hint-slice-run-148.jsonl`.

### Shared loop grammar rejection (rejected)

A serial ARM64 overlay allowed the dot-loop recognizer to report when an
unsupported opcode also proved the immediately following min-plus recognizer
would reject the body. Other dot rejections retained the min-plus scan. Two
15-pair fresh-process Darwin ARM64 runs across 148 artifacts, Go 1.27.1 with
`GOMAXPROCS=1` and one worker, measured candidate/current geometric compile
ratios of 0.9949 and 0.9972 and peak-RSS ratios of 1.0001 and 0.9998. ARM64
backend and public API tests passed, and all 148 native-image hashes plus the
giant fixture matched the preceding branch. The small compile movement did not
justify coupling two recognizers' opcode grammars without further invariant
and mutation-specific tests, so the overlay was discarded. Overlay and samples:
`/tmp/wago-loop-grammar.json` and `/tmp/wago-loop-grammar{,-repeat}-148.jsonl`.

### Direct default optimization capture (rejected)

A prototype captured the existing ARM64 default optimization map and packed
selection in one lock-held pass, avoiding the intermediate full `[]Info`
descriptor slice and subsequent map traversal. Non-ARM64 and unavailable
snapshot paths retained the original implementation. Fifteen paired
fresh-process Darwin ARM64 samples across 148 artifacts, Go 1.27.1 with
`GOMAXPROCS=1` and one worker, gave candidate/current geometric ratios of
1.0060 for compile and 1.0062 for peak RSS. Native sizes matched; byte-image,
concurrent configuration mutation and broader correctness were not qualified.
The allocation-oriented change did not improve the target measurements and was
discarded. Overlay and samples: `/tmp/wago-direct-opt.json` and
`/tmp/wago-direct-opt-148.jsonl`.

### CoreMark finalizer profile and bounded lineage scan (reverted)

A Linux ARM64 Go 1.27.1 profile of 10,000 repeated public CoreMark compiles,
`GOMAXPROCS=1` and one worker, attributed 13.7% of samples cumulatively to
`finalizePeepholes`, 65.5% to `bodyLoop`, and 5.3% to hint `scanExpr`. These
figures overlap and are not additive; repeated compilation is a hotspot guide,
not cold latency. A separate instrumented Darwin scan found 940 bytes after the
last boolean-lineage candidate in one CoreMark function, 748 bytes across two
yyjson functions, and 580 bytes across two PCRE2 functions. This is a small
sample and instrumentation changes the build.

A prototype scanned backwards after earlier finalizer rewrites to find the last
remaining compare/select candidate, then stopped lineage fact propagation there.
It preserved full-function bounds for its flag and value safety checks. Focused
and full ARM64 backend, public API and `wago_regalloccheck` tests passed; a
separated-pair regression test passed; 148 native image hashes plus the giant
fixture matched; and TinyGo 0.41.1 with Go 1.25.8 built and compiled tiny-add.
Two 15-pair rich-probe cohort runs against the preceding branch showed compile
geometric ratios of 0.9946 and 0.9952 with RSS ratios of 1.0000 and 1.0004;
the final actual source build measured 0.9964 and 1.0004. However, a 15-pair
comparison with the committed lean caller measured 1.0021 for compile and
1.0019 for RSS against that same preceding branch. Versus exact main the lean
caller measured 1.0063 compile and 1.0029 RSS. These caller-sensitive,
sub-percent results do not establish a general gain, so the implementation and
its regression test were reverted.

Evidence: `/tmp/wago-coremark-linux.cpu`, `/tmp/wago-lineage-window.txt`,
`/tmp/wago-lineage-tail{,-repeat}-148.jsonl`,
`/tmp/wago-lineage-final-148.jsonl`, `/tmp/wago-lineage-v-prior-lean-148.jsonl`,
and `/tmp/wago-lineage-v-main-148.jsonl`. The shared lock covered builds, tests,
profiling and captures.

### Native-word classification preflight (discarded)

A prototype grouped the existing native finalizer's preflight checks by the
instruction's high byte, keeping their full masks and preserving the existing
branch and indirect-branch checks. ARM64 backend tests passed. A five-pair
fresh-process comparison of the lean public-compile harness across all 148
hash-verified artifacts measured candidate/prior geometric ratios of 1.0037
for compile time and 1.0019 for peak RSS. Native code sizes matched, but this
experiment did not check native hashes or execution. The change was discarded
because it did not improve either target; the short run cannot resolve small
changes precisely. Raw samples: `/tmp/wago-classified-finalizer.jsonl`. The
shared host lock covered the build, test, and measurement batches.

### Go PGO diagnostic for the compiler hot path

Built the same lean Darwin ARM64 public-compile caller at `9265a5890` with
Go 1.27.1's `-pgo` option using the earlier Linux ARM64 CoreMark repeated-
compile profile (`/tmp/wago-coremark-linux.cpu`); the control used the same
source and toolchain without PGO. Both use `GOMAXPROCS=1` and one function
worker. Under the shared host lock, 15 paired fresh-process samples per each
of the 148 hash-verified artifacts measured PGO/control geometric ratios of
1.0014 for compile time and 1.0106 for peak RSS. The arithmetic means of
workload-median compile times were 383.4 and 378.1 microseconds for control
and PGO, respectively. Native code sizes matched, but hashes and execution
were not checked. This is a build-policy comparison on one revision, not a
candidate-versus-main result.

By control compile-time quartile, the geometric compile ratios were 1.0090,
1.0076, 0.9997 and 0.9893, from smallest to largest; yyjson and PCRE2 alone
measured 0.963 and 0.951. RSS rose about 1% in every quartile. A Linux
repeated-CoreMark profile may be a poor or biased training profile for cold
Darwin compilation, and per-workload variation remains possible. This probe
suggests compiler code layout and inlining merit investigation for larger
bodies, but does not meet the cohort or RSS targets and is not enabled in the
project. Raw samples: `/tmp/wago-pgo-coremark-148.jsonl`.

The PGO build's symbol and inlining diagnostics showed substantial compiler
code growth: for example, `bodyLoop` grew from 1,840 to 4,480 bytes and
`opBlock` from 6,384 to 13,040 bytes. This is correlation, not an attribution
of the RSS change or the larger-body speedup. The PGO build inlined the
checked `Reader.U32` at several hot backend call sites. In the ordinary build,
Go reported inlining costs of 100 and 115 for `U32` and `I32` against its
budget of 80. A checked fast-path refactor that moved the slow paths to
non-inlined helpers still cost 103 and 108, so it did not achieve the intended
inlining and was discarded. Wasm and ARM64 backend tests passed before the
helper annotation; the final transient variant was not benchmarked or
qualified. Diagnostic logs: `/tmp/wago-inline-{ordinary,pgo,wasm,reader}.log`.

### Inlined one-byte immediate path (discarded)

An ARM64 lowering probe added an inlinable, bounds-checked one-byte unsigned
immediate reader for `local.get`, `local.set`/`local.tee`, and the scalar
memory alignment. Multi-byte and missing immediates continued through the
existing full decoder. Wasm and ARM64 backend suites passed. Fifteen paired
Darwin fresh-process samples across all 148 hash-verified artifacts, using the
lean public-compile probe, Go 1.27.1, one function worker and `GOMAXPROCS=1`,
measured candidate/control geometric ratios of 1.00002 for compile time and
0.99990 for peak RSS; native sizes matched. The individual CoreMark, yyjson,
and PCRE2 compile medians were approximately 1% faster, but that does not
establish a broad benefit or byte/execution parity. The additional decoder path
was discarded. The shared host lock covered build, tests and capture. Raw
samples: `/tmp/wago-inline-reader-148.jsonl`.

### Absent interval-plan admission

Local reads previously entered both interval activation and final-transfer
helpers even when no interval plan existed; local writes similarly entered the
activation helper. ARM64 lowering now checks for an existing interval plan
before those calls. The helpers and register decisions are unchanged when the
plan exists. The ARM64 backend, public runtime and `wago_regalloccheck` backend
suites passed. Native image hashes matched the preceding implementation for
all 148 recorded artifacts and the giant live-prefix fixture.

Two 15-pair Darwin ARM64 fresh-process comparisons against the preceding branch,
Go 1.27.1, one function worker and `GOMAXPROCS=1`, measured compile geometric
ratios of 0.99775 and 0.99683 and peak-RSS ratios of 0.99795 and 0.99803.
These sub-percent results are sensitive to host noise, especially for individual
small workloads; they do not meet the overall objective. Native hash equality
is not a metadata or execution-oracle check. The shared host lock covered both
captures and the test/build batches. Raw samples:
`/tmp/wago-interval-admission{,-repeat}-148.jsonl`.

### Pinned-local recovery guard (discarded)

An ARM64 lowering probe avoided calling the existing pinned-local recovery
helper when a nonzero local was already resident in its register. The ARM64
backend suite passed. Fifteen paired Darwin fresh-process samples across all
148 hash-verified artifacts, using Go 1.27.1, `GOMAXPROCS=1` and one worker,
measured candidate/control geometric ratios of 1.0027 for compile time and
1.0021 for peak RSS. Native code sizes matched, but hashes and execution were
not checked. The extra condition did not demonstrate a benefit and was
removed. The shared host lock covered build, tests and capture. Raw samples:
`/tmp/wago-pin-recovery-148.jsonl`.

### Live-range control scratch clearing (discarded)

A worker-reset probe cleared the active control-merge and GC-root slice lengths
instead of their full retained capacities. The ARM64 backend and public runtime
suites passed. Fifteen paired Darwin fresh-process samples across 148
hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1`, and one function worker,
gave candidate/control geometric ratios of 0.9981 for compile and 1.0025 for
peak RSS. CoreMark, yyjson, and PCRE2 compile medians were 1.012, 1.010, and
1.006 times control respectively. The small mixed result did not justify the
change; native hashes and execution were not qualified. The shared host lock
covered build, tests, and capture. Raw samples: `/tmp/wago-control-reset-148.jsonl`.

### Reusing cached value-fact policy (discarded)

ARM64 function setup already records whether value-fact optimizations are
selected. A probe reused this field in place of the equivalent resolved policy
bit tests throughout lowering. Two 15-pair Darwin ARM64 fresh-process runs over
the 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1`, one worker,
measured candidate/control geometric compile ratios of 0.9896 and 0.9899, but
peak-RSS ratios of 1.0039 and 1.0037. PCRE2 compile medians were 1.013 and
1.011 times control. A narrower variant affecting only operand and memory paths
measured 1.0016 for compile and 1.0020 for RSS in one 15-pair run. Native sizes
matched in the broad runs; hashes and execution were not checked. The broad
prototype also failed four isolated backend tests because their manually
constructed function states did not initialize the cached field. Those
fixtures were not changed or requalified. Both variants were discarded due to
the repeatable RSS increase and PCRE2 regression. The host lock covered the
builds, the attempted test suite and captures. Raw samples:
`/tmp/wago-valuefacts-{cache,cache-repeat,narrow}-148.jsonl`.

### Outlined import metadata (discarded)

A probe moved function, memory, table, global and tag import metadata handling
into an out-of-line helper called only when the module has imports. The common
`compileModuleMetadata` host symbol shrank from 18,528 to 12,880 bytes; the new
helper was 5,952 bytes. Runtime and ARM64 backend suites passed. Fifteen paired
Darwin ARM64 fresh-process samples across the 148 hash-verified artifacts, Go
1.27.1, `GOMAXPROCS=1`, and one worker, measured candidate/control geometric
ratios of 1.0014 for compile and 1.0023 for peak RSS. Native sizes matched,
but image hashes, metadata parity and execution were not checked. The result did
not justify the extra boundary and was discarded. The host lock covered build,
tests and capture. Raw samples: `/tmp/wago-metadata-outline-148.jsonl`.

### Constant-fold operand-slot reuse (discarded)

An ARM64 prototype reused the first operand slot for a binary constant fold,
keeping the existing allocation path in profiling and register-check builds.
The ARM64 backend suite passed. Fifteen paired Darwin ARM64 fresh-process
samples across 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1` and one
worker, measured candidate/control geometric ratios of 1.0037 for compile time
and 1.0046 for peak RSS. Native sizes matched, but native hashes, execution,
source-origin metadata, and giant-body behavior were not qualified. The
prototype was discarded because it did not improve the cohort targets. The
host lock covered build, test and capture. Raw samples:
`/tmp/wago-const-reuse-148.jsonl`.

The remote main reference was rechecked as
`266b67c7b947b363c04802c3500a10646dd22984` after this probe.

### Planning option cost census and vector-recipe hints

A diagnostic sweep disabled each of the 17 planning options individually, using
one Go 1.27.1 public-compile probe and three alternating fresh-process pairs for
all 148 hash-verified artifacts (`GOMAXPROCS=1`, one worker). It is a noisy
ranking, not a production policy or an additive accounting. Disabling
`dot-loop-vector` measured a 0.9657 geometric compile ratio; that option gates
multiple distinct vector recipes and changed native sizes on 31 artifacts.
`interval-region-pins` measured 0.9826 and changed sizes on six; individual
other options ranged from 0.9871 to 1.0027. Each comparison used the same
`WithOptimizations` setup for both variants. Size changes do not establish
execution impact, and unchanged sizes do not prove byte identity. No option
was disabled in production. Raw samples: `/tmp/wago-option-cost-148.jsonl`;
probe source and driver: `/tmp/wago-policy-cost-single.go` and
`/tmp/wago-option-cost-148.py`.

A follow-up prototype recorded the presence of i32 multiply and select during
the existing function-hint walk, then avoided the dot-product or min-plus
recognizer only when its necessary opcode was absent. It covered byte-backed and
structured input; the ARM64 backend suite passed. Fifteen paired lean-probe
Darwin samples over 148 artifacts gave candidate/control geometric ratios of
0.9987 for compile and 1.0023 for peak RSS; native sizes matched. Native hashes,
execution and feature-profile correctness were not qualified. Since these two
recognizers cover only part of the option's work and the result was mixed, the
prototype was discarded. Raw samples: `/tmp/wago-recipe-hints-148.jsonl`.
The shared host lock covered builds, test and both measurement batches.

### Shared integer map prefix (discarded)

An ARM64 prototype recorded at most 24 decoded opcode classes during the
integer-load map screen and reused that bounded result for the immediately
following integer-word map screen. Each recognizer retained its own work limit;
incomplete shared screens fell back to the original word-map scan. The ARM64
backend suite passed. Two 15-pair Darwin ARM64 fresh-process comparisons across
148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1` and one function worker,
measured candidate/control compile geometric ratios of 0.9994 and 1.0005 and
RSS ratios of 1.0004 and 1.0003. CoreMark changed from 0.921 in the first
capture to 0.995 in the repeat; yyjson changed from 0.984 to 1.008. Native
sizes matched; hashes, execution, malformed-prefix and budget-boundary parity
were not separately qualified. The prototype was discarded because the cost
and complexity were not supported by a repeatable cohort gain. The shared host
lock covered builds, tests and both captures. Raw samples:
`/tmp/wago-shared-map-prefix{,-repeat}-148.jsonl`.

### Vector planning follow-up

The individual `dot-loop-vector` policy comparison was repeated with 15 paired
fresh processes per artifact using the same explicit `WithOptimizations` path
for both variants. Disabled/enabled geometric ratios were 0.9633 for compile
and 0.9966 for peak RSS; native sizes changed for 31 of 148 hash-verified
artifacts. This confirms a cost signal in this caller, but the option controls
multiple recognizers and changes lowering; it is not a safe default change.
Raw samples: `/tmp/wago-dot-cost-repeat-148.jsonl`.

A separate max-sum screen prototype replaced general instruction classification
with checked local/immediate reads and the existing memory-width-aware scalar
memarg skip. ARM64 backend tests passed. Fifteen paired lean-probe Darwin
samples gave candidate/control geometric ratios of 1.0026 for compile and
1.0025 for peak RSS, with matching native sizes. Image hashes, malformed-input
screen parity and execution were not qualified; the prototype was discarded.
Raw samples: `/tmp/wago-maxsum-screen-148.jsonl`.

Matched Go CPU profiles of 50,000 repeated CoreMark compilations per variant
were also captured (`/tmp/wago-dot-{enabled,disabled}-paired.cpu`). Both
variants used `WithOptimizations`, and they emitted different native code.
The enabled/disabled sample difference was scattered across validation,
lowering, runtime events and vector recognizers, so it does not isolate a
particular removable scan. These repeated-process profiles are not fresh-process
latency or RSS measurements. Earlier profiles without matched configuration
(`wago-dot-{enabled,disabled}{,-50k}.cpu`) are not used for attribution. The
host lock covered builds, tests, timing and profiling.

### Stripped standard-Go executable diagnostic

The lean public-compile probe was rebuilt from the same branch source with Go
1.27.1 linker flags `-s -w`. The executable shrank from approximately 9.3 MiB
to 6.1 MiB on disk. Fifteen paired Darwin ARM64 fresh-process samples over the
148 hash-verified artifacts, with `GOMAXPROCS=1` and one worker, measured
stripped/unstripped geometric ratios of 1.0020 for compile and 1.0022 for peak
RSS. Mean workload-median peak RSS was 7,237,521 versus 7,253,020 bytes.
Native code sizes matched; native hashes and execution were not checked. This
is a build-flag comparison on one revision, not a source improvement or a
candidate-versus-main result. It does not indicate that reducing debug/symbol
file bytes meaningfully reduces this caller's RSS. The shared host lock covered
the build and capture. Raw samples: `/tmp/wago-stripped-go-148.jsonl`.

### Standard map clone for execution snapshots (discarded)

A snapshot probe replaced the existing independent export-map copy loop with
standard Go `maps.Clone`, preserving nil behavior and separate ownership. The
public runtime and ARM64 backend suites passed. Fifteen paired Darwin ARM64
fresh-process comparisons across 148 hash-verified artifacts, Go 1.27.1,
`GOMAXPROCS=1` and one function worker, measured candidate/control geometric
ratios of 1.0152 for compile time and 1.0067 for peak RSS. Native sizes matched;
image hashes, full execution oracles and TinyGo were not checked. The prototype
was discarded because it worsened both cohort metrics. The shared host lock
covered build, tests and capture. Raw samples: `/tmp/wago-maps-clone-148.jsonl`.

### Imported-function count handoff (discarded)

An ARM64 prototype carried the imported-function count already computed by
module setup in the worker's existing module-type cache. Function compilation
and lowering reused it, with a direct-count fallback for standalone states.
The ARM64 backend and public runtime suites passed. Fifteen paired Darwin ARM64
fresh-process samples across 148 hash-verified artifacts, Go 1.27.1,
`GOMAXPROCS=1` and one worker, measured candidate/control geometric ratios of
1.0001 for compile and 1.0016 for peak RSS. Native sizes matched, but native
hashes, concurrency, mutation, and execution were not separately qualified.
The additional state and cross-file plumbing were discarded without a
measurable benefit. The shared host lock covered build, tests and capture. Raw
samples: `/tmp/wago-import-handoff-148.jsonl`.

### Empty execution-snapshot maps (discarded)

A snapshot probe represented empty private function/global export maps as nil
instead of allocating empty copies; public metadata maps remained unchanged.
Runtime and ARM64 backend suites passed. Fifteen paired Darwin ARM64 fresh-
process samples across 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1`
and one worker, measured candidate/control geometric ratios of 1.0068 for
compile time and 1.0023 for peak RSS. Native hashes, full execution oracles and
all snapshot consumers were not separately qualified. The prototype was
removed because it did not improve the targets. The host lock covered build,
tests and capture. Raw samples: `/tmp/wago-empty-snapshot-map-148.jsonl`.

### Startup configuration footprint controls

Two Go 1.27.1 Darwin ARM64 programs read the same hash-verified artifacts with
`GOMAXPROCS=1`, then exited without compiling. One linked Wago and constructed
the ordinary one-worker config; the other did not link Wago. Fifteen paired
fresh processes per artifact measured mean workload-median peak RSS of 4.641
MiB with Wago versus 3.828 MiB without it. These are different executables;
link layout, initialization and imported dependencies all differ, so their
0.813 MiB difference is not a causal breakdown or a source-change saving.
Raw samples: `/tmp/wago-config-v-stub-148.jsonl`.

A second probe used one identical Wago-linked binary and switched only config
construction after input reading. Fifteen paired processes per artifact gave
mean workload-median peaks of 4.584 MiB with config versus 4.565 MiB without,
a 1.0041 geometric ratio. The small difference is sensitive to process layout
and high-water accounting. Both are before compilation and are not directly
interchangeable with the earlier lean probe's 5.225 MiB floor: caller and
binary layout changed. This suggests config construction alone is not a
multi-MiB target in this caller. The shared host lock covered all builds and
captures. Sources and data: `/tmp/wago-{config-floor,no-library-floor,config-toggle}.go`
and `/tmp/wago-config-toggle-148.jsonl`.

### Exact-main refresh after interval admission

A fresh paired comparison used main `266b67c7b947b363c04802c3500a10646dd22984`
and the branch including `d24144a30`, Go 1.27.1 on Darwin ARM64, one function
worker and `GOMAXPROCS=1`. Fifteen fresh-process pairs for each of the 148
hash-verified artifacts measured candidate/main geometric ratios of 0.9985
for compile time and 0.9985 for peak RSS; arithmetic means of per-workload
ratios were 0.9990 and 0.9985. Mean workload-median compile was 396.4 versus
383.1 microseconds, and mean workload-median peak RSS was 6.914 versus 6.904
MiB (main then branch). Native sizes matched. These comparisons remain far
short of the requested 30% compile and 31% RSS reductions. Raw samples:
`/tmp/wago-interval-v-main-148.jsonl`.

A separate current-source adapter and the same-toolchain main adapter passed
all 148 exact steady-execution oracles in five paired launches of nine timed
samples after warmups. Candidate/main time ratios were 1.0085 geometric and
1.0152 arithmetic; the initial tiny-add ratio was 2.970 with interval
[0.867, 7.055], illustrating timer noise. A 30-launch, 30-sample repeat of
four initial outliers measured tiny add 1.029 [0.966, 1.097], QOI encode 1.006
[0.989, 1.024], Welford 0.992 [0.974, 1.008], and Wasm-to-host call 1.009
[0.929, 1.094]; all passed oracles and all intervals included parity. This
repeat qualifies those four samples, not every workload or all possible
regressions. The 149 native-image hashes previously matched the prior branch,
which had matched main, but this does not compare all metadata. Captures are
`/tmp/wago-interval-v-main-exec/` and
`/tmp/wago-interval-v-main-exec-outliers/`. The shared host lock covered builds
and all captures; AC power was confirmed after the run.

### Private-constant worker workspace (discarded)

A prototype moved the fixed private-global initializer and local-constant arrays
from per-function state into reusable ARM64 worker scratch, borrowing that
workspace only after a private-global proof became eligible. The ARM64 backend
and public runtime suites passed. Fifteen paired Darwin ARM64 fresh-process
samples across 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1` and one
worker, gave candidate/control geometric ratios of 1.0203 for compile time and
1.0046 for peak RSS. Native sizes matched; exact image hashes, repeated-worker
lifetime, execution and TinyGo were not separately qualified. The prototype
was discarded because it worsened both cohort metrics. The shared host lock
covered build, tests and capture. Raw samples: `/tmp/wago-private-workspace-148.jsonl`.

### Small scalar signature keys (discarded)

A static census of local function type indices in the 148 recorded artifacts
found the canonical `i32 -> i32` signature in 123 workloads. A prototype
precomputed the existing SHA-derived key for every canonical zero-or-one-input,
zero-or-one-result numeric/vector signature, preserving the original hash path
for other shapes. Wasm, ARM64 backend and runtime suites passed. Fifteen paired
Darwin ARM64 fresh-process samples over the hash-verified cohort, Go 1.27.1,
`GOMAXPROCS=1` and one worker, gave candidate/control geometric ratios of
0.9976 for compile time and 1.0029 for peak RSS. Native sizes matched; a full
key-table equivalence test, native hashes and execution were not separately
qualified. The prototype was discarded because it did not improve the combined
targets. The shared host lock covered builds, census, tests and capture. Census
and samples: `/tmp/wago-signature-census.txt` and `/tmp/wago-scalar-keys-148.jsonl`.

### Lazy frontend error contexts (discarded)

A frontend probe deferred formatting function-type error contexts until an
unsupported or complex type actually needed them. A second variant also
avoided formatting ordinary memory contexts before successful admission,
reusing the same check and constructing its context only on rejection. The
frontend, ARM64 backend and public runtime suites passed for both. In 15 paired
Darwin ARM64 fresh-process samples across 148 hash-verified artifacts, Go
1.27.1, `GOMAXPROCS=1` and one worker, the type-only candidate/control
geometric ratios were 0.9976 compile and 1.0048 peak RSS. The combined version
measured 1.0038 and 1.0034. Native hashes, all diagnostic-text variants and
execution were not separately qualified. Both prototypes were discarded. The
shared host lock covered builds, tests and captures. Raw samples:
`/tmp/wago-lazy-{type-context,contexts}-148.jsonl`.

### Vector planning hash census and i32-load handoff

With `dot-loop-vector` enabled and disabled through the same public config path,
exact native-image hashes matched for 117 of the 148 hash-verified artifacts;
the other 31 differed. In the previous 15-pair compile capture, disabling the
option gave geometric compile ratios of 0.9727 among the 117 matching images
and 0.9284 among the 31 differing images. These are grouped observational
results, not proof that all of the difference is failed recognition or that
metadata is equal. Hash results: `/tmp/wago-vector-policy-hashes-148.json`.

A follow-up ARM64 prototype recorded `i32.load` during the existing byte/AST
hint walk and skipped five vector recipe recognizers when the entire function
had no such load, with inlined bodies retaining the original checks. The ARM64
backend and public runtime suites passed. Fifteen paired Darwin ARM64 fresh-
process samples across the 148 artifacts, Go 1.27.1, `GOMAXPROCS=1` and one
worker, measured candidate/control geometric ratios of 1.0001 for compile and
1.0041 for peak RSS. Native sizes matched; exact hashes, inlining corner cases,
feature-profile and execution parity were not separately qualified. The
prototype was discarded. The shared host lock covered builds, tests and
captures. Raw samples: `/tmp/wago-vector-load-fact-148.jsonl`.

### Shared vector recipe eligibility (discarded)

An ARM64 prototype evaluated the common policy, interruptibility, exception,
inlining, custom-instruction, memory-width and shared-memory checks once per
eligible loop, leaving each vector recipe's remaining checks and call order in
place. ARM64 backend and public runtime suites passed. On 148 hash-verified
artifacts, 15 alternating fresh-process pairs with Go 1.27.1, one worker and
`GOMAXPROCS=1` gave candidate/control geometric ratios of 0.9965 for compile
time and 1.0066 for peak RSS; native sizes matched. Exact image hashes and
execution were not separately qualified. A virtual machine was consuming CPU
during preparation, so the timing result may include interference. The
prototype was discarded because it did not materially improve the combined
targets. The shared host lock covered the build, tests and capture; the host
reported AC power. Raw samples: `/tmp/wago-common-vector-148.jsonl`.

### Native preflight predicate ordering (discarded)

An ARM64 prototype moved native instruction mask checks ahead of function-level
eligibility checks for five existing finalizer candidate screens, without
changing their recipes. ARM64 backend and public runtime suites passed. Two
15-pair fresh-process comparisons over the 148 hash-verified artifacts, Go
1.27.1, one worker and `GOMAXPROCS=1`, measured candidate/control geometric
compile ratios of 0.9969 and 0.9995, and peak-RSS ratios of 1.0005 and 0.9999.
Native sizes matched; byte hashes and execution were not separately checked.
The repeat did not support a meaningful gain, so the prototype was discarded.
The shared host lock covered build, tests and captures. A virtual machine was
using CPU after the repeat, and the host reported AC power. Raw samples:
`/tmp/wago-mask-first{,-repeat}-148.jsonl`.

### Oversized streamed function scratch lifetime

The serial streaming path capped its reusable function buffer at 2 MiB, but
the assembler still held a slice referencing an oversized buffer after the
buffer was streamed. It now drops that reference at the same boundary. A
synthetic module with two consecutive functions generated a 5,600,224-byte
native image. With a diagnostic forced GC at the first function's streaming
checkpoint, live Go heap was 9,020,864 bytes before and 6,055,680 after the
change. This is a single instrumented live-heap comparison, not peak RSS.

Twenty paired Darwin ARM64 fresh processes for that fixture measured median
compile times of 123.65 and 122.30 ms and peak RSS of 30,924,800 and
30,965,760 bytes before and after. The small timing and RSS differences do not
establish an improvement; the code image hashes matched. Fifteen paired
fresh-process samples over the 148 hash-verified artifacts gave
candidate/control geometric ratios of 0.9924 compile and 1.0044 peak RSS;
native image hashes matched for all 148. These runs used Go 1.27.1,
`GOMAXPROCS=1`, one worker, and the shared host lock. ARM64 backend and public
runtime suites passed, as did the focused scratch-retention check with and
without register-allocation checks. Raw captures and diagnostic:
`/tmp/wago-stream-two-giant-compare.jsonl`,
`/tmp/wago-stream-release-148.jsonl`, and `/tmp/wago-stream-scratch-live.go`.

### Mapped scratch for oversized streamed functions

For Darwin ARM64 file-backed streaming, functions with at least 512 KiB of
Wasm body now emit into a bounded anonymous mapping, released after streaming.
Mapping failure falls back to heap scratch; native output exceeding the mapping
uses the assembler's ordinary append-growth path. The reservation is capped at
64 MiB of virtual address space and is separate from the final code image.

On the synthetic two-giant-function module, two independent 20-pair fresh-
process comparisons measured candidate/control median peak-RSS ratios of
0.5122 and 0.5102, with compile ratios of 1.0199 and 1.0076. In the final
run, median peak RSS was 30,973,952 versus 15,802,368 bytes and compile time
121.93 versus 122.85 ms, before and after. This is a large-body improvement,
not a cohort-wide result. On the 148 hash-verified ordinary artifacts, 15 pairs
with the final build gave geometric ratios of 0.9969 compile and 1.0004 peak
RSS; esbuild measured 0.9908 and 0.9994 in 12 pairs using the preceding
prototype. These small changes are not evidence of a general improvement.

Native hashes matched for all 148 artifacts, esbuild, the two-giant module,
and a distinct module whose second function exceeded the mapping estimate.
The Darwin regression verifies the overflow path against heap staging and
executes the resulting function, including its divide-by-zero trap. ARM64
backend and public runtime suites passed, as did the focused test with
register-allocation checks. TinyGo 0.41.1 with Go 1.25.8 built and compiled
the tiny fixture; this does not test the standard-Go Darwin streaming path.
Go 1.27.1, `GOMAXPROCS=1`, one worker, and the shared lock were used for the
paired measurements. Raw samples: `/tmp/wago-stream-mapped-two-giant.jsonl`,
`/tmp/wago-stream-mapped-giant-final.jsonl`,
`/tmp/wago-stream-mapped-final-148.jsonl`, and
`/tmp/wago-stream-mapped-esbuild.jsonl`.

### Reused mapped function scratch (discarded)

A follow-up prototype retained mappings of up to 16 MiB only across adjacent,
non-omitted large streamed functions, releasing them on a larger reservation,
streaming fallback, or module completion. In 30 paired fresh-process runs of
the synthetic two-giant-function module, candidate/control median compile
time was 1.0149 and peak RSS was 1.0016; native sizes matched. The existing
mapped-growth execution and trap regression passed, but exact hashes, broader
correctness, and cohort execution were not separately qualified. Because this
small sample showed no improvement, the added lifetime complexity was
discarded. Go 1.27.1, one worker and `GOMAXPROCS=1` were used under the shared
host lock. Raw samples: `/tmp/wago-stream-mapped-reuse-giant.jsonl`.

### Mapped scratch versus exact main

The final mapped-scratch build was compared directly with main
`266b67c7b947b363c04802c3500a10646dd22984`, using the same Go 1.27.1 Darwin
ARM64 public-compile harness, one worker and `GOMAXPROCS=1`. On the synthetic
two-giant-function module, 20 paired fresh processes gave median compile
times of 134.26 and 119.48 ms and peak RSS of 48,349,184 and 15,818,752 bytes
(main then branch). Ratios were 0.8899 compile and 0.3272 peak RSS. The
5,600,224-byte native image hash matched exactly. This is a synthetic
large-body result and does not establish the cohort-wide target.

In 15 paired fresh processes for each of 148 hash-verified artifacts, the
branch/main geometric ratios were 1.0020 compile and 1.0034 peak RSS;
arithmetic means of workload ratios were 1.0027 and 1.0034. Mean workload-
median peak RSS was 6.912 MiB on main and 6.936 MiB on the branch. Native
sizes matched; this capture did not repeat the execution-oracle comparison.
The shared host lock covered both batches. Raw samples:
`/tmp/wago-stream-giant-v-main.jsonl` and
`/tmp/wago-stream-mapped-v-main-148.jsonl`.

### Memory-width handoff (discarded)

An ARM64 prototype computed memory-zero's address width once for each scalar
integer or floating load and passed it through existing bounds-range and
address-mode lowering, replacing repeated cached-width lookups. ARM64 backend
and public runtime suites passed. Fifteen paired Darwin ARM64 fresh-process
samples across 148 hash-verified artifacts, Go 1.27.1, one worker and
`GOMAXPROCS=1`, gave candidate/control geometric ratios of 0.9993 for compile
time and 1.0006 for peak RSS. Native sizes matched; exact hashes, all feature
profiles and execution were not separately qualified. The prototype was
discarded because the measurement did not support a meaningful gain. The
shared host lock covered build, tests and capture. Raw samples:
`/tmp/wago-memory-width-148.jsonl`.

### Core numeric fallthrough scan

The bounded fallthrough-block proof now directly advances over core numeric
opcodes with no immediates, retaining the existing classifier for proposal-
gated instructions. An exhaustive test checks the shortcut's opcode range
against that classifier. Two 15-pair Darwin ARM64 fresh-process comparisons
across 148 hash-verified artifacts, Go 1.27.1, one worker and `GOMAXPROCS=1`,
measured candidate/control geometric compile ratios of 0.9953 and 0.9927,
with peak-RSS ratios of 1.0001 and 1.0002. These sub-percent timing results
are sensitive to noise and do not meet the overall target. Native-image hashes
matched for all 148 artifacts and two giant synthetic modules, though this is
not a metadata or full execution-oracle comparison. Shared scanner, ARM64
backend and public runtime suites passed, along with focused register-check
tests. TinyGo 0.41.1 using Go 1.25.8 built and compiled the tiny fixture. The
shared host lock covered builds, tests and captures. Raw samples:
`/tmp/wago-fallthrough-numeric{,-repeat}-148.jsonl`.

### Scalar fallthrough immediate decoding (discarded)

A follow-up prototype decoded local/global indices, scalar memory arguments,
and numeric constants directly in the bounded fallthrough scan. Its parity
test compared the existing classifier across valid and malformed immediate
samples, memory32, memory64 and mixed-memory modules. Shared scanner, ARM64
backend and public runtime suites passed. Two 15-pair Darwin ARM64 cohort
captures of an initial variant measured candidate/control geometric compile
ratios of 0.9938 and 0.9875, with peak-RSS ratios of 0.9999 and 1.0006. After
rewriting the same prototype's dispatch into a simpler conditional switch,
two 15-pair captures measured compile ratios of 0.9975 and 1.0009 and RSS
ratios of 0.9979 in both. Native sizes matched; byte-image and execution
parity were not separately checked. The final version was discarded because
its small compile changes were inconsistent. These runs used Go 1.27.1,
`GOMAXPROCS=1`, one worker and the shared host lock. Raw samples:
`/tmp/wago-fallthrough-scalar{,-repeat,-final,-final-repeat}-148.jsonl`.

### Cohort-weighted profiles and pointer-free control merges

A diagnostic compiled all 148 recorded artifacts repeatedly in one process,
choosing per-artifact iteration counts inversely proportional to its earlier
fresh-process median. The workload mix is only approximate: repeated compiles,
GC, profiling overhead and the retained input set differ from cold processes.
The Linux ARM64 profile had 2.82 seconds of samples: ARM64 `bodyLoop` was
44.7% cumulative, finalization 11.7%, hint computation 8.5% and validation
9.6%; these values overlap and are not additive. The Darwin profile was
dominated by runtime scheduler and memory-system samples, so it is not used to
assign equivalent compiler-stage percentages. Sources, plan and profiles are
`/tmp/wago-weighted-profile.go`, `/tmp/wago-weighted-profile-plan.tsv`, and
`/tmp/wago-weighted-profile{,-linux}.cpu`. The shared host lock covered both
builds and captures; the Linux profile ran in Docker.

ARM64 control-merge records now contain no pointers. Rare overflow ends, cold
edges and exception state live in a sparse scratch sidecar whose indices are
recycled when merge slots move. The sidecar capacity is included in control
scratch statistics; separately allocated payloads remain outside that fixed-
record accounting. A focused test covers recycling a moved slot without
clobbering a live neighbor, and another guards the pointer-free record.

Two 15-pair Darwin ARM64 fresh-process cohort captures of the final build
against the preceding branch measured candidate/control geometric compile
ratios of 0.9939 and 0.9941 and peak-RSS ratios of 0.9992 in both. In a
separate 15-pair comparison against exact main
`266b67c7b947b363c04802c3500a10646dd22984`, the geometric ratios were 0.9865
compile and 1.0025 peak RSS; mean workload-median peak RSS was 6.912 and
6.929 MiB respectively. These modest, noisy changes fall short of the goal.
All 148 native image hashes matched main; another comparison matched the
preceding branch for those artifacts and two giant synthetic modules.

Both adapters passed all 148 exact execution oracles in five paired launches
of nine timed samples. Candidate/main execution time ratios averaged 1.0122
geometrically and 1.0181 arithmetically; small-call timing was particularly
noisy. Repeating 14 initially slow workloads for 30 launches of 30 samples
gave confidence intervals containing parity for each, including tiny add and
`many_funcs`. This does not prove parity for every workload or all metadata.
ARM64 backend and public runtime suites, full backend register-check tests,
targeted race and diagnostics tests passed. TinyGo 0.41.1 with Go 1.25.8 built
and compiled the tiny fixture. The shared lock covered tests and captures. Raw
samples are `/tmp/wago-pointerfree-final{,-repeat,-v-main}-148.jsonl`; execution
captures are `/tmp/wago-pointerfree-v-main-exec/` and
`/tmp/wago-pointerfree-v-main-outliers/`.

### Pointer-free control-frame experiments (discarded)

After the pointer-free merge change, a prototype moved variable control-frame
types into its sparse extra sidecar, making the common frame pointer-free and
reducing its size from 72 to 48 bytes. It also kept single-result function and
inline frames in their existing scalar result field. ARM64 backend and public
runtime suites passed. Two 15-pair Darwin ARM64 fresh-process cohort captures
gave candidate/control geometric ratios of 0.9977 and 0.9982 compile, with
peak-RSS ratios of 1.0073 and 1.0071. Native sizes matched; exact image hashes
and execution were not separately qualified.

A `MemProfileRate=1` PCRE2 allocation census attributed 42.05 KiB before and
23.91 KiB after to control-frame growth, but extra-sidecar growth rose from
18.56 to 47.86 KiB. Total profiled allocation, including the 304 KiB input,
rose from 655.41 to 666.53 KiB. These are perturbed allocation diagnostics,
not RSS attribution. A second variant stored rare type slices indirectly
instead of enlarging every sidecar. Its allocation census total was 668.91
KiB; 15 paired cohort samples measured compile and RSS ratios of 1.0042 and
1.0058. Backend and runtime suites passed, and native sizes matched, but the
variant was not further qualified. Both prototypes were discarded. Captures
used Go 1.27.1, `GOMAXPROCS=1`, one worker, and the shared lock. Raw samples:
`/tmp/wago-pointerfree-frame{,-repeat,-indirect}-148.jsonl`; allocation
profiles: `/tmp/wago-frame-alloc-{before,after}.pb.gz` and
`/tmp/wago-frame-indirect-alloc.pb.gz`.

### Indexed control-frame type headers (discarded)

A further ARM64 prototype stored variable frame type-slice headers in a
function-local, stack-disciplined scratch arena and kept a 32-bit index in
each frame. The common frame became pointer-free and 56 bytes, without
enlarging the existing merge-extra records. ARM64 backend and public runtime
suites passed. Two 15-pair Darwin ARM64 fresh-process comparisons over 148
hash-verified artifacts gave candidate/control geometric compile ratios of
1.0055 and 1.0074, and peak-RSS ratios of 1.0032 and 1.0037. Native sizes
matched; image hashes, execution, sidecar capacity limits and full lifetime
corner cases were not separately qualified.

A `MemProfileRate=1` PCRE2 allocation census measured 648.34 KiB including
the 304 KiB input, versus 655.41 KiB in the preceding branch's same-driver
census. This is a perturbed allocation diagnostic, not RSS. The prototype
was discarded because process-level metrics worsened. Go 1.27.1,
`GOMAXPROCS=1`, one worker and the shared host lock were used. Raw samples:
`/tmp/wago-indexed-frame-types{,-repeat}-148.jsonl`; allocation profile:
`/tmp/wago-indexed-frame-alloc.pb.gz`.

### Shared finalizer branch inventory (discarded)

An ARM64 prototype reused branch targets from the finalizer's existing first
scan for keyed indexed-base reuse, adding backward-target bits and a branch
count. It fell back to the original encoder scan when preceding peepholes
could have changed branches, for indirect branches, or outside the bounded
function size. Encoder, ARM64 backend and public runtime suites passed. Fifteen
paired Darwin ARM64 fresh-process samples over 148 hash-verified artifacts,
Go 1.27.1, `GOMAXPROCS=1` and one worker, gave candidate/control geometric
ratios of 1.0019 compile and 1.0067 peak RSS. Native sizes matched; image
hashes, all rewrite combinations and execution were not separately qualified.
The prototype was discarded because the bookkeeping did not pay for itself.
The shared host lock covered build, tests and capture. Raw samples:
`/tmp/wago-finalizer-shared-branches-148.jsonl`.

### Bounded boolean-lineage scan

The ARM64 finalizer records the last possible boolean-lineage consumer during
its existing instruction scan. It limits the subsequent lineage scan when
earlier rewrites cannot have created or moved a consumer, and otherwise keeps
the full scan. Deadness checks still see the entire function. An instrumented
diagnostic found this path in 15 of 148 workloads, skipping 2,800 native words
across 22 functions; instrumentation is not a performance measurement.

Two 15-pair fresh-process comparisons against the preceding branch produced
geometric candidate/control compile ratios of 0.9961 and 0.9897, and RSS ratios
of 0.9994 and 0.9992. These small differences are noisy. In a separate 15-pair
comparison against exact main `266b67c7b947b363c04802c3500a10646dd22984`,
compile and peak-RSS ratios were 0.9889 and 1.0020; mean workload-median RSS
was 6.91 MiB for main and 6.93 MiB for this candidate. The overall goals remain
unmet. All 148 native image hashes plus two giant-body cases matched the
preceding branch; the direct main comparison also matched native sizes.

All 148 execution oracles passed in five paired launches of nine samples;
candidate/control time ratios were 1.0040 geometrically and 1.0063
arithmetically. Twelve initially slow or noisy workloads were repeated for 30
launches of 30 samples, and each confidence interval included parity. ARM64
backend, public runtime, register-check and focused lineage tests passed.
TinyGo 0.41.1 with Go 1.25.8 built and compiled the tiny fixture. Tests and
captures used the shared host lock. Compile captures are
`/tmp/wago-lineage-shared-tail{,-repeat}-148.jsonl` and
`/tmp/wago-lineage-tail-v-main-final-148.jsonl`; execution captures are
`/tmp/wago-lineage-shared-tail-exec-run/` and
`/tmp/wago-lineage-shared-tail-exec-repeat/`.

### Explicit-bounds local proof census

A diagnostic instrumented the existing local-address proof on all 148
hash-verified artifacts with explicit bounds checks, one worker, and Go 1.27.1
on Darwin ARM64. It recorded 404 eligible proof invocations, of which 107
reached the end of the function and 96 retained at least one bound. The
eligible bodies contained 312,902 bytes and the proof read 218,457 bytes;
the remainder was avoided by its existing early exit. These count invocations
across compilations, not unique source functions or compile-time samples.

A conservative diagnostic also counted 66 invocations where writes from
producers incapable of supplying either fact had already invalidated every
eligible local. It only observes the prefix the existing proof reads, so a
complete hint scan could identify more. This is a coverage estimate, not an
implemented hint or a performance result. A full handoff would need to retain
the exact bound and alignment semantics, account for its per-instruction and
per-function storage costs, and preserve the existing fallback for incomplete
hints. Normal signal-based Darwin compilation does not run this proof; the
earlier Linux weighted profile attributed 3.6% of samples cumulatively to it.
The shared host lock covered build and census. The instrumentation and output
are `/tmp/wago-address-proof-census.go` and
`/tmp/wago-address-proof-conservative-census.txt`.

### Hint-to-backend local-address handoff (discarded)

A prototype computed the existing whole-function bound and alignment facts
during the serial ARM64 hint scan and retained bounded summaries for later
explicit-bounds lowering. It retained the existing scan as a fallback for
parallel hinting, AST-backed bodies and functions outside the proof's limits.
ARM64 backend and public runtime suites passed, and the native image hashes
matched the preceding branch for all 148 explicit-bounds artifacts.

Two 15-pair explicit-bounds fresh-process captures gave candidate/control
geometric compile ratios of 0.9998 and 0.9984, with peak-RSS ratios of 0.9988
and 0.9983. A separate 15-pair default Darwin bounds-mode capture measured
1.0059 compile and 1.0033 RSS. These small figures are noisy, but show no
compelling return for the added scan bookkeeping and summary storage. The
prototype was discarded without further correctness qualification. All builds,
tests and measurements used the shared host lock. Raw data are
`/tmp/wago-address-handoff-{explicit,explicit-repeat,default}-148.jsonl` and
`/tmp/wago-address-handoff-image-148.jsonl`; the exploratory changes are
`/tmp/wago-address-handoff-prototype.patch` and
`/tmp/wago-address-handoff-prototype.go`.

### Validator control-stack growth (discarded)

A validator prototype doubled control-stack capacity instead of relying on
Go's slice growth, with initial capacities of eight and then two frames in
separate builds. The validator, ARM64 backend and public runtime suites passed
with the eight-frame version. In 15 paired Darwin ARM64 fresh-process samples
across the 148 hash-verified workloads, the eight-frame version measured
candidate/control geometric ratios of 1.0023 compile and 1.0074 peak RSS; the
two-frame version measured 1.0029 and 1.0046. These small differences are noisy,
but neither indicates the intended improvement.

A perturbed `MemProfileRate=1` PCRE2 allocation census for the two-frame
version attributed 42.28 KiB to validator control growth, versus 47.53 KiB in
an earlier branch binary's same-driver census. Total allocation including the
304 KiB input was 645.94 versus 651.19 KiB. Those are allocation diagnostics,
not RSS, and the earlier binary differs in unrelated backend details. The
prototype was discarded before native-image and execution qualification. The
shared host lock covered builds, tests, measurements and census. Raw captures
are `/tmp/wago-validator-geom{,-small}-148.jsonl` and
`/tmp/wago-validator-geom-{small,prior}-alloc.pb.gz`.

### Expanded scalar validation run (discarded)

A validator prototype kept one-byte scalar global accesses and complete f32/f64
constants in the existing batched scalar run. Invalid, immutable, reference,
multi-byte and truncated cases fell back to the existing validator. Focused
fallback tests and the validator, ARM64 backend and public runtime suites
passed for the initial ordering. A second version placed the new cases after
the existing common cases.

Fifteen paired Darwin ARM64 fresh-process samples across the 148 hash-verified
artifacts gave initial candidate/control geometric ratios of 1.0061 compile
and 1.0076 peak RSS; the reordered version measured 1.0064 and 1.0078. These
small process-level differences are noisy and do not isolate dispatch from
binary layout. Native-image hashes and execution were not separately checked;
the prototype was discarded before further qualification. The shared host
lock covered builds, tests and captures. Raw samples and patch are
`/tmp/wago-scalar-global{,-reordered}-148.jsonl` and
`/tmp/wago-scalar-global-prototype.patch`.

### Vector recipe scan census

An instrumented ARM64 build counted scanner invocations and consumed source
bytes for selected vector recognizers across the 148 hash-verified artifacts.
It observed 2,254 float-prefix scans reading 16,426 bytes, followed by 439
float inspections reading 14,050 bytes; 2,055 max-sum prefix scans reading
17,287 bytes; 497 dot inspections reading 6,157 bytes; 973 min-plus
inspections reading 11,606 bytes; and 276 integer-word inspections reading
8,843 bytes. At least one of these scans ran in 114 workloads. Counts are
summed across compilations, not unique functions, and bytes can be revisited by
multiple recognizers. The diagnostic does not cover every recognizer, measure
CPU time, identify successful plans, or attribute the earlier cost of the
`dot-loop-vector` option. Instrumentation and code layout perturb behavior.

The short mean prefix scans suggest that eliminating byte decoding alone may
not explain the option's observed compile cost; per-attempt setup and the
remaining recognition and emission paths also need investigation. The shared
host lock covered the build and corpus run. Raw output and overlay are
`/tmp/wago-recipe-census-148.txt` and `/tmp/wago-recipe-census-overlay.json`.

### Individual vector recipe ablations

Seven diagnostic ARM64 builds bypassed one vector recipe emitter each while
leaving the other option checks in place. Seven alternating fresh-process
pairs per artifact compared each build with the preceding branch on all 148
hash-verified artifacts using Go 1.27.1, `GOMAXPROCS=1` and one worker.
Candidate/control geometric compile ratios were 1.0032 for max-sum, 0.9986
for dot, 0.9971 for min-plus, 1.0121 for float-map, 0.9911 for integer-word
map, 1.0039 for integer-load map and 1.0064 for absolute reduction. Peak-RSS
ratios ranged from 0.9983 to 1.0066. Native sizes changed for 1, 1, 1, 7,
19, 4 and 1 artifacts, respectively.

For the integer-word ablation, the compile geometric ratio was 0.9962 for the
129 artifacts with matching native sizes and 0.9576 for the 19 with changed
sizes. This partition is observational: matching sizes do not prove matching
bytes, and the emitter also contains planning and successful emission. The
builds changed linked host-code layout and may change later recipe admission;
seven pairs are a noisy screen, not an additive cost attribution or a safe
optimization policy. No emitter was disabled in production. Each capture
held and released the shared host lock separately. Raw samples and overlays
are `/tmp/wago-recipe-disabled-<name>-148.jsonl` and
`/tmp/wago-recipe-disable-<name>.json` for the seven names above.

### Vector workspace reset (discarded)

An ARM64 prototype reset the integer-word planner's scalar state while
retaining its overwritten node, local and store arrays; the use tables still
reset at their existing proof boundary. A follow-up also retained the
float-map planner's overwritten arrays while clearing its invariants and
scalar state. The integer version passed ARM64 backend, public runtime and
register-check suites, including a rejected-candidate-then-successful-reuse
test. The combined version passed backend and public runtime suites.

Fifteen paired Darwin ARM64 fresh-process samples on 148 hash-verified
artifacts gave integer-only candidate/control geometric ratios of 1.0025
compile and 1.0045 peak RSS; the combined variant measured 1.0049 and 1.0044.
Native sizes matched. These small differences are noisy, and the proposed
reset would require stronger stale-state and image-parity qualification. It
was discarded because it showed no process-level benefit. The shared host
lock covered builds, tests and captures. Raw samples and patch are
`/tmp/wago-{word,vector}-reset-148.jsonl` and
`/tmp/wago-vector-reset-prototype.patch`.

### Outlined segment metadata (discarded)

A prototype moved element and data segment metadata construction into a
non-inlined helper, skipping it for modules without segments or segment state.
The public runtime and ARM64 backend suites passed. The Darwin probe's common
metadata function shrank from 18,528 to 13,472 host-code bytes, with a
5,184-byte helper. Fifteen paired fresh-process samples across the 148
hash-verified artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave
candidate/control geometric ratios of 1.0059 compile and 1.0025 peak RSS.
Native code sizes matched; exact images, metadata equality and execution were
not separately qualified. This noisy process-level result does not show a
benefit from the smaller function, so the prototype was discarded. The shared
host lock covered tests, builds and capture. Raw samples and patch are
`/tmp/wago-metadata-segments-148.jsonl` and
`/tmp/wago-metadata-segments-prototype.patch`.

### ARM64 memory effect regression

A public ARM64 regression checks a load between two stores to the same byte,
followed by a potentially out-of-bounds load and another store. Normal calls
must return the first loaded value and observe the final store; trapping calls
must preserve the earlier store and not perform the later one. The test covers
explicit and, where available, signal-based bounds checks with bounds
optimizations both enabled and disabled. On this Darwin ARM64 host, a
`wago_codegenstats` diagnostic reported `static-bounds-elide=4` for the
explicit-bounds optimized case; the regression therefore exercises a proof
that removes checks while preserving memory order. The focused public and
backend loop/trap tests passed, as did the public regression with race
instrumentation. The shared host lock covered these checks. This is a
correctness gate, not a performance improvement. Diagnostic output is
`/tmp/wago-memory-effect-diagnostics.txt`.

### Initialized operand allocation (discarded)

An ARM64 prototype allocated concrete and deferred operand records with their
already-known payload in one operation, while keeping the zero-initialized
allocation interface for other callers. ARM64 backend, public runtime and
register-check suites passed. Fifteen paired Darwin ARM64 fresh-process
samples over 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1` and one
worker, gave candidate/control geometric ratios of 1.0114 compile and 1.0049
peak RSS. Native sizes matched; image hashes and execution were not separately
qualified. The prototype was discarded before further qualification because
it did not improve the measured path. The shared host lock covered builds,
tests and capture. Raw samples and patch are `/tmp/wago-operand-init-148.jsonl`
and `/tmp/wago-operand-init-prototype.patch`.

### Decoder module-header owner (discarded)

A prototype stored the decoded module header alongside the compiler's reusable
descriptor scratch rather than allocating it separately. Reset cleared the
header on both successful and failed decoding; a focused test covered reuse
and a malformed late section. Wasm validator, ARM64 backend and public runtime
suites passed. In 15 paired Darwin ARM64 fresh-process samples on the 148
hash-verified artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, the
candidate/control geometric ratios were 1.0149 compile and 1.0081 peak RSS.
Native sizes matched, but image hashes, execution and TinyGo lifetime behavior
were not separately qualified. The prototype was discarded before further
qualification because it did not improve the measured path. The shared host
lock covered builds, tests and capture. Raw samples and patch are
`/tmp/wago-decode-owner-148.jsonl` and
`/tmp/wago-decode-owner-prototype.patch`.

### ARM64 startup flag helper (discarded)

A diagnostic overlay replaced 191 simple ARM64 environment comparisons with
calls to shared non-inlined comparison helpers, preserving each read in its
original initializer position. The package initializer shrank from 18,384 to
14,944 host-code bytes; the two helpers added 96 bytes. Fifteen paired Darwin
ARM64 fresh-process samples on 148 hash-verified artifacts, Go 1.27.1 with
`GOMAXPROCS=1` and one worker, measured candidate/control geometric ratios of
0.9968 compile and 1.0013 peak RSS. Compile timing starts after process
startup, so it does not measure initialization latency. Native sizes matched;
nondefault environment behavior, byte images and execution were not separately
qualified. The overlay was discarded because it did not reduce measured RSS.
The shared host lock covered build and capture. Raw samples and overlay are
`/tmp/wago-env-helper-148.jsonl` and `/tmp/wago-env-helper-overlay.json`.
The remote `main` reference was rechecked at
`266b67c7b947b363c04802c3500a10646dd22984`.

### Bounded operand emission run (discarded)

An ARM64 prototype extended the existing pure-integer emission run to include
local reads and integer constants. It left effects, trapping integer
operations, control transfers and pending operand-arena rewinds with the
ordinary driver. The initial version reused the normal instruction dispatcher;
a follow-up extracted the local-read lowering and handled constants directly.
The ARM64 backend and public runtime suites passed for both; the initial
version also passed register-check tests and matched all 148 native image
hashes against the preceding branch.

Fifteen paired Darwin ARM64 fresh-process samples on 148 hash-verified
artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave initial
candidate/control geometric ratios of 1.0042 compile and 1.0067 peak RSS; the
direct version measured 1.0107 and 1.0049. Native sizes matched. The direct
version's hashes and execution were not separately qualified. Both versions
were discarded because they failed to improve the measured path. The shared
host lock covered builds, tests and captures. Raw samples and the final patch
are `/tmp/wago-operand-run{,-direct}-148.jsonl`,
`/tmp/wago-operand-run-image-148.jsonl`, and
`/tmp/wago-operand-run-direct-prototype.patch`.

### Finalizer follow-up scan bounds (discarded)

An instrumented ARM64 census counted selected finalizer invocations across the
148 artifacts: 299 store-forward scans for functions totaling 692,912 native
bytes, 193 common-exit comparison scans totaling 562,292 bytes, 29 branch-pair
scans totaling 162,108 bytes, 49 lineage calls totaling 99,532 bytes, four
guarded-test calls totaling 7,724 bytes and three zero-branch thread calls
totaling 7,856 bytes. Counts are per compilation, and the byte totals are
function sizes at entry, not exact bytes read or CPU cost. A separate census
found only four repeated-store indirect-branch scans, totaling 16,328 bytes.
Instrumentation changes the build.

A prototype used the existing first native-word scan to bound the later
common-exit comparison search to its first and last possible roots, retaining
the full function for flag-liveness checks. Backend, public runtime and
register-check suites passed, including a full-versus-bounded search test.
Fifteen paired Darwin ARM64 fresh-process samples on 148 hash-verified
artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, measured
candidate/control geometric ratios of 0.9991 compile and 1.0039 peak RSS.
Native sizes matched; image hashes and execution were not separately qualified.
The small mixed result did not justify the extra preflight state, so the
prototype was discarded. The shared host lock covered builds, tests and
captures. Raw outputs and patch are `/tmp/wago-finalscan-census.txt`,
`/tmp/wago-repeated-indirect-census.txt`, `/tmp/wago-exit-range-148.jsonl`
and `/tmp/wago-exit-range-prototype.patch`.

### Validation-to-inline-planning handoff (discarded)

A prototype passed the already-produced validation analysis into the ARM64
backend and skipped inline-target construction when that analysis belonged to
the same immutable module and proved there were no direct calls. Missing or
unrelated analysis kept the original planner. ARM64 backend and public runtime
suites passed. Fifteen paired Darwin ARM64 fresh-process samples across 148
hash-verified artifacts, Go 1.27.1 with `GOMAXPROCS=1` and one worker, gave
candidate/control geometric ratios of 1.0115 compile and 1.0029 peak RSS.
Native sizes matched; image hashes, stale-analysis mutation cases and execution
were not separately qualified. This single consumer did not justify its
handoff overhead, so the prototype was discarded. It does not establish the
cost or benefit of collecting richer hints directly during validation. The
shared host lock covered builds, tests and capture. Raw samples and patch are
`/tmp/wago-validation-inline-148.jsonl` and
`/tmp/wago-validation-inline-prototype.patch`.

### Shared dot and min-plus loop scan (discarded)

A prototype handed the existing bounded symbolic scratch from the dot-loop
recognizer to the min-plus recognizer when their accepted opcode prefixes
matched. It preserved the original fallback when dot recognition was ineligible
and skipped min-plus only when its grammar was already impossible. ARM64
backend, public runtime and register-check suites passed. Fifteen paired
fresh-process samples across 148 hash-verified artifacts on Darwin ARM64, Go
1.27.1, `GOMAXPROCS=1` and one worker, gave candidate/control geometric ratios
of 1.0037 compile and 1.0067 peak RSS. Native sizes matched; image hashes and
execution were not separately qualified. The mixed-to-negative measurement did
not justify the extra state and coupling, so the prototype was discarded. The
shared host lock covered builds, tests and capture. Raw samples and patch are
`/tmp/wago-dot-min-shared-148.jsonl` and `/tmp/wago-dot-min-shared.patch`.

### Checked U32 reader inlining diagnostics

Two source-only probes moved the checked `Reader.U32` slow path into a
non-inlined helper while retaining the existing malformed-LEB handling. The
ordinary Go 1.27.1 build still rejected the fast path for inlining: the
variant with two explicit fallback calls cost 166 against the budget of 80;
a single-fallback variant cost 98. The first passed the Wasm validator and
ARM64 backend suites. Neither was timed or fully qualified, and both were
removed. These results do not rule out a different reader design or a gain
from profile-guided builds. Compiler diagnostics are
`/tmp/wago-reader-inline{,2}.log`; the shared host lock covered the builds and
tests.

### Native load preflight shortcut (discarded)

A prototype skipped the native finalizer's per-word candidate checks for
unsigned-offset integer load words. Neighbor-dependent checks still inspected
the complete native stream. ARM64 backend and public runtime suites passed.
Fifteen paired fresh-process measurements across 148 hash-verified artifacts
on Darwin ARM64, Go 1.27.1, `GOMAXPROCS=1` and one worker gave
candidate/control geometric ratios of 1.0032 for compile and 0.9998 for peak
RSS. Native sizes matched; native hashes, individual feature configurations,
and execution were not separately checked. An active virtual machine consumed
CPU during the batch, so the small timing difference is noisy. The extra
shortcut was discarded without claiming a reliable regression. The shared host
lock covered builds, tests and capture. Patch, samples and interference audit:
`/tmp/wago-finalizer-load.patch`, `/tmp/wago-finalizer-load-148.jsonl`, and
`/tmp/wago-finalizer-load-audit.txt`.

### Interleaved validation and ARM64 hint collection (discarded)

A serial prototype invoked the existing hint scanner immediately after each
function validated, retaining the module-wide call, global, and local
summaries needed before native emission. The summaries were private until all
functions validated; parallel validation, profiling, changed policy and
memory-grow call collection used the existing fallback. This changed the
scheduling of two existing body walks; it did not fuse their instruction
decoding or eliminate either walk. Validator, ARM64 backend and public runtime
suites passed, and interleaved summaries matched ordinary serial summaries for
the CoreMark and json-as SIMD fixtures. Late-invalid-body handling was tested
at the validation observer boundary.

The collector refactor alone measured candidate/control geometric ratios of
1.0169 compile and 1.0124 peak RSS in 15 paired fresh-process samples across
148 hash-verified artifacts. The integrated prototype measured 1.0184 compile
and 1.0005 RSS in a separate 15-pair run. Native sizes matched in both; exact
image hashes, full execution, arbitrary invalid modules, all policy fallbacks,
and cross-architecture builds were not separately qualified. A virtual machine
was active during both captures, so small timing differences are uncertain.
The approach showed no benefit and was discarded; a useful next design needs
to share decoded instruction work rather than simply interleave two scans.
The shared host lock covered builds, tests and captures. Samples, audits,
tracked-file patch and prototype wrapper files are
`/tmp/wago-hint-{walk,interleaved}-148.jsonl`,
`/tmp/wago-hint-{walk,interleaved}-audit.txt`,
`/tmp/wago-hint-interleaved.patch`, and
`/tmp/wago-validation-hints-{arm64,other}.go`.

### Fused handoff ordering constraints

The current code has a more specific ordering constraint than needing each
function's local hints before emission: `CompileModuleWith` picks pinned module
globals from aggregate scores and decides host adapters from cross-function
call counts after `computeModuleHintsWithGrowCalls` has scanned every body.
These decisions can affect native bytes of earlier functions. Moving validation
and emission together one function at a time cannot preserve current lowering
decisions unless those module summaries are available first, emission is
deferred, or the decisions change and are requalified. The interleaving
experiment above did not solve this dependency or share decoding.

The byte-backed validator also has multiple paths a fused consumer must cover:
`stepScalarRun`, direct scalar, memory, numeric, control and call cases, and the
generic `decodeDirectOp` fallback. A hook only in the generic decoder would miss
common instructions. A consumer must observe successfully validated instructions
in source order and discard its results on a later validation error, including
errors after earlier functions validated. These are source inspection findings,
not a completed implementation or a new performance measurement.

### Function-local validation tape storage diagnostic

A temporary serial validator probe recorded each successfully decoded public-
path instruction into a reusable function-local, pointer-free tape. Its
16-byte record contained source start/end, opcode and up to four raw immediate
bytes. A second probe used an 8-byte start/raw-immediate record. Neither was a
Valent, contained value identities, decoded all wide immediates, carried effects,
or replaced hint or native-emission scans. Both capped recording at 16,384
instructions per function and stopped recording beyond that limit. These are
storage-and-recording diagnostics, not candidate compiler architectures.

On 148 hash-verified artifacts the 16-byte tape retained mean and median
capacities of 19,837 and 8,192 bytes per module; the 8-byte tape retained 9,918
and 4,096 bytes. yyjson and PCRE2 each overflowed one function, and the
synthetic two-giant-function module overflowed both functions, with a maximum
of 1,400,002 observed instructions in one. Peak retained tape capacity was
262,144 and 131,072 bytes respectively. The probe counted the public analysis-
enabled byte validator path; these figures exclude any additional side arrays,
SSA operands, allocator state and all workers beyond the single serial worker.

Fifteen paired Darwin ARM64 fresh-process samples per artifact, Go 1.27.1,
`GOMAXPROCS=1` and one worker, measured 16-byte candidate/control geometric
ratios of 1.0381 compile and 1.0168 peak RSS; 8-byte ratios were 1.0338 and
1.0164. Native sizes matched; byte hashes, execution and full opcode-level tape
coverage were not checked. An active virtual machine was present in both runs.
The overhead would need to be recovered by consumers before such a design could
improve the whole path; these probes do not measure a fused consumer or set a
fundamental lower bound. The initial diagnostic failed the validator's fixed-
size and allocation tests; after gating recording to analysis-enabled validation,
the targeted allocation tests, ARM64 backend and public runtime suites passed,
but the fixed-size assertion remained intentionally incompatible. The probe was
removed. The shared host lock covered builds, tests, captures and censuses.
Raw samples, audits, census, patch and record variants are
`/tmp/wago-validation-tape{,-8}-148.jsonl`,
`/tmp/wago-validation-tape{,-8}-audit.txt`,
`/tmp/wago-validation-tape{,-8}-census.jsonl`,
`/tmp/wago-validation-tape.patch`, and
`/tmp/wago-validation-tape-{16,8}.go`.

### Cryptographic dependency startup diagnostic

A deliberately non-production Go overlay replaced every linked `crypto/sha256`
use with a small non-cryptographic stub and replaced random reference tokens
with the earlier constant stub. The resulting compile-only caller had no
`crypto` packages in its `go list -deps`; it does not preserve digests,
reference-token safety, or general program behavior and is not a candidate.
The ordinary and stubbed probes used the same source caller and Go 1.27.1.

Nine paired fresh processes per each of 148 hash-verified inputs on Darwin
ARM64, `GOMAXPROCS=1` and one worker, measured mean workload-median RSS of
5,561,372 versus 5,413,584 bytes before compilation, and 7,272,171 versus
7,177,410 bytes after compilation, for normal versus stub. The geometric
compile-time ratio was 1.0038 and native sizes matched. The executables have
different layouts and initialization, the fake digest can change compiler
behavior, and native bytes and execution were not qualified; this is not a
causal attribution or a safe optimization. A virtual machine was active during
the run. Removing both dependencies even in this invalid build did not approach
the target, so the stub was removed. The shared host lock covered builds and
capture. Overlay generator, stub, samples and audit are
`/tmp/wago-no-crypto-overlay.py`, `/tmp/wago-no-crypto-stub.go`,
`/tmp/wago-no-crypto-floor-148.jsonl`, and `/tmp/wago-no-crypto-audit.txt`.

### Outlined dispatcher with lean caller (discarded)

The earlier reference/prefixed opcode dispatcher split was reapplied to the
current ARM64 driver without reverting later interval guards. Backend, public
runtime and register-check suites passed. Fifteen paired Darwin ARM64 fresh-
process samples across 148 hash-verified artifacts, Go 1.27.1, `GOMAXPROCS=1`
and one worker, gave candidate/control geometric ratios of 1.0078 compile and
1.0090 peak RSS with the lean public compile caller. Native sizes matched;
exact hashes and execution were not separately checked. A virtual machine and
Docker renderer were active. This comparison does not reproduce the earlier
rich-caller compile gain, and the split was discarded. The shared host lock
covered builds, tests and capture. Patch, samples and audit:
`/tmp/wago-outline-lean.patch`, `/tmp/wago-outline-lean-148.jsonl`, and
`/tmp/wago-outline-lean-audit.txt`.

### Depth-triggered validator control reservation (discarded)

A prototype reserved 128 validator control frames when a body of at least
4 KiB reached eight nested frames, preserving the ordinary growth path for
shallow or smaller bodies. Validator, ARM64 backend and public runtime suites
passed. Fifteen paired fresh-process Darwin ARM64 samples across 148 hash-
verified artifacts, Go 1.27.1, `GOMAXPROCS=1` and one worker, gave
candidate/control geometric ratios of 0.9942 for compile and 1.0071 for peak
RSS; PCRE2 compile measured 1.0043 and yyjson 1.0232 in this run. Native sizes
matched; exact hashes, execution and a separate allocation census were not
checked. A busy virtual machine was present, and the sub-percent cohort timing
movement is noisy. The extra reservation did not improve measured RSS and was
discarded. The shared host lock covered builds, tests and capture. Patch,
samples and audit: `/tmp/wago-validator-reserve.patch`,
`/tmp/wago-validator-reserve-148.jsonl`, and
`/tmp/wago-validator-reserve-audit.txt`.

### Shared scalar source-effect classification

The existing integer opcode table now carries a source-level trap bit for
integer division and remainder. ARM64's bounded integer run uses that same
lookup for selection and trap admission, retaining source-order fallback for
trapping and unknown instructions. A small shared source-effect classification
also distinguishes scalar memory reads, memory writes, traps, and mutable local
and global access; instructions not explicitly classified, including prefixed
families, conservatively report all effects. This is an initial classification,
not complete function/block effect summaries or a general scheduler. Native
register clobbers and safepoints are not represented by these Wasm effects.
Tests exhaustively compare the integer admission guard over all 256 opcode bytes
and verify that clearing a bounds trap does not clear a memory dependency.

Shared, ARM64 backend, public runtime and backend register-check suites passed,
including the public trap/effect-order regression; the shared package also
cross-compiled for Linux AMD64. TinyGo 0.41.1 with Go 1.25.8 built the probe
and compiled the tiny fixture. All 148 cohort native image hashes and two
giant-body image hashes matched the preceding branch.

Two 15-pair Darwin ARM64 fresh-process captures across 148 hash-verified
artifacts, Go 1.27.1, `GOMAXPROCS=1` and one worker, gave candidate/control
geometric compile ratios of 0.9980 and 0.9996, and peak-RSS ratios of 1.0021
and 1.0022. These do not establish a compile improvement and show a small RSS
increase. The unchanged native images do not independently establish metadata
parity. Both execution adapters passed all 148 exact result oracles in five
paired launches of nine samples; execution candidate/control ratios averaged
1.0079 geometrically and 1.0106 arithmetically. Thirteen initially slow or
noisy workloads were repeated for 30 launches of 30 samples; all result oracles
passed and every interval included parity. A virtual machine was active during
captures. The shared host lock covered builds, tests, measurements and execution.
Raw captures are `/tmp/wago-pure-int-effects{,-repeat}-148.jsonl`, image hashes
are `/tmp/wago-pure-int-effects-parity.jsonl`, and execution receipts are
`/tmp/wago-pure-int-effects-exec-{run,repeat}/` with corresponding audits.
The overall 30% compile and 31% RSS targets remain unmet.

### Shared scalar memory-effect proof

The source-effect definitions now include a scalar memory-access descriptor
with memory index, width, relative range and separately tracked bounds/other
trap causes. A bounds proof clears only the classified bounds trap; memory
read/write effects and unclassified or other trap causes remain. Its disjoint
range proof requires an independently proven equal dynamic base and the same
memory index: different imports may alias. The existing ARM64 pending-load
versus store check now uses this proof with its existing base test and lowering
order. This is one consumer, not complete per-instruction effect tracking or a
function-wide scheduler.

Shared, ARM64 backend and public runtime suites passed, as did targeted
`wago_codegenstats` alias/shared-memory checks and `wago_regalloccheck`
pending-load checks. Tests cover overlapping and adjacent ranges, negative
relative offsets, unknown width, different indices, integer overflow, and
bounds proof with an additional or unclassified trap. TinyGo 0.41.1 with Go
1.25.8 built the probe and compiled tiny-add. Corrected native-image parity
matched all 148 artifacts and both giant fixtures against `44ced171f`.

Two 15-pair Darwin ARM64 fresh-process captures over the 148 hash-verified
artifacts, Go 1.27.1, `GOMAXPROCS=1` and one worker, gave candidate/control
geometric compile ratios of 1.0039 and 1.0022, with peak-RSS ratios of 0.9998
in both. The small compile increase and essentially flat RSS do not establish
a performance gain. Both adapters passed all 148 exact execution oracles in
five paired launches of nine samples; execution candidate/control ratios were
1.0031 geometrically and 1.0058 arithmetically. Eleven initially slow or noisy
workloads were repeated for 30 launches of 30 samples; all oracles passed and
every confidence interval included parity. The host had an active virtual
machine. The shared lock covered builds, tests and captures. Samples, corrected
image hashes, execution receipts and audits are
`/tmp/wago-memory-effect-proof{,-repeat}-148.jsonl`,
`/tmp/wago-memory-effect-proof-parity.jsonl`,
`/tmp/wago-memory-effect-proof-exec-{run,repeat}/`, and corresponding audit
files. Overall compile and RSS targets remain unmet.

### Pending operand-effect summary (discarded)

An ARM64 prototype maintained conservative memory-read and integer-trap bits
for the current operand schedule, clearing them only when the schedule became
empty. It skipped pending-effect and alias scans when the relevant bit was
absent, retained the existing bytecode-order materialization otherwise, and
preserved the bits across arena rewind. The initial version updated the bits in
the generic node push; a follow-up moved bookkeeping to load and division
producers and added a register-check invariant scan. The initial version passed
ARM64 backend, public runtime, register-check and focused alias suites and
matched 148 native images and two giant fixtures. The sparse follow-up passed
backend, public runtime and register-check suites; its native hashes, execution,
additional producer-specific test and TinyGo behavior were not qualified.

Fifteen paired Darwin ARM64 fresh-process samples across 148 hash-verified
artifacts, Go 1.27.1, `GOMAXPROCS=1` and one worker, measured initial
candidate/control geometric ratios of 1.0205 compile and 1.0019 peak RSS; the
sparse follow-up measured 1.0056 compile and 1.0048 RSS. These results do not
establish a gain. An instrumented single-compilation census counted 53,705
pending-effect calls, of which 33,625 were skipped, and 14,057 pending-load
before-store calls, of which 12,066 were skipped. Those 45,691 skipped walks
would have visited 71,526 nodes in total; instrumentation changes code and the
counts do not attribute time. CoreMark had 442 skipped walks and 698 skipped
nodes; PCRE2 had 12,007 and 17,417. The avoided walks were generally short, so
the extra bookkeeping was discarded. An active virtual machine was present;
the shared lock covered builds, tests, timing and census. Evidence:
`/tmp/wago-pending-effects{,-sparse}-148.jsonl`,
`/tmp/wago-pending-effects-parity.jsonl`,
`/tmp/wago-pending-effects-census2.jsonl`, and
`/tmp/wago-pending-effects-{sparse,census}.patch`.

### Plain function-type metadata handoff (discarded)

A frontend prototype built plain function descriptors directly rather than
allocating the general flattened GC-type index. A follow-up carried the
validator's existing stricter singleton-function-type proof to the builder,
with the original builder for absent or unrelated analysis. A third version
avoided the direct path for single-type modules, which already have a fast
path. The direct builder's focused tests compared descriptors and fallback
errors with general GC lowering; the handoff tests covered successful, missing,
mismatched and late-failed validation. Frontend, Wasm, ARM64 backend, public
runtime and register-check suites passed for the first handoff; the narrower
version passed Wasm, frontend and public runtime suites. Native sizes matched;
image hashes, full execution, all feature profiles and TinyGo were not checked.

A structural census found function-only types without supers in all 148
artifacts; 40 had more than one type, totaling 193 types, and 108 had one.
This census does not establish whether every artifact also met the validator's
stricter no-reference proof. The general intermediate record is 24 bytes, so
removing all 193 multi-type records would save only about 31 allocated bytes
per workload on average, before allocator rounding and other work.

Fifteen paired Darwin ARM64 fresh-process samples per artifact, Go 1.27.1,
`GOMAXPROCS=1` and one worker, gave candidate/control geometric compile and
RSS ratios of 1.0085/1.0050 for direct construction, 1.0173/1.0049 for the
first validation handoff, and 1.0044/1.0049 for the narrower handoff. An active
virtual machine was present, especially during the first handoff; these small
timing movements are noisy. None demonstrated a benefit, so all three were
discarded. The shared lock covered builds, tests and captures. Raw data and
patches: `/tmp/wago-{plain-gc-metadata,validated-plain-metadata,validated-plain-metadata-v2}-148.jsonl`,
`/tmp/wago-plain-gc-metadata-census.tsv`, and
`/tmp/wago-{plain-gc-metadata,validated-plain-metadata-v1,validated-plain-metadata-v2}.patch`.

### Cohort-weighted Go PGO diagnostics

The lean public compile probe at `1c26c39fc` was built with standard Go 1.27.1
using each earlier cohort-weighted Linux and Darwin CPU profile, and against
the same source built with PGO off. These profiles come from repeated compiles
in one process, not cold launches. Fifteen paired Darwin ARM64 fresh-process
samples per artifact across the 148 hash-verified artifacts, `GOMAXPROCS=1`
and one worker, measured Linux-profile PGO/control geometric ratios of 1.0129
compile and 1.0016 peak RSS; the Darwin-profile ratios were 1.0065 and 1.0008.
The Linux-profile build measured 0.9815 for yyjson and 0.9599 for PCRE2 but
1.0829 for tiny-add in this capture. Native sizes matched; image hashes,
execution, feature profiles and TinyGo were not qualified. An active virtual
machine was present, especially for the Linux-profile run. PGO is a caller
build policy, not an automatic source improvement for library users; neither
profile was retained as a project default. The shared host lock covered builds
and captures. Profiles, samples and audits: `/tmp/wago-weighted-profile{,-linux}.cpu`,
`/tmp/wago-weighted-{linux,darwin}-pgo-148.jsonl`, and corresponding audits.

### Inlined local-index byte read (discarded)

An ARM64 prototype added an inlinable checked one-byte u32 reader at local.get,
local.set and local.tee, falling back without advancing the cursor for longer
or truncated immediates. Exhaustive first-byte and malformed-input reader
tests, Wasm validator, ARM64 backend, public runtime and register-check suites
passed. Go reported the helper inlineable at cost 31; the host scalar dispatcher
increased from 4,416 to 4,496 bytes. Fifteen paired Darwin ARM64 fresh-process
samples across 148 hash-verified artifacts measured candidate/control geometric
ratios of 1.0036 compile and 1.0042 peak RSS. Native sizes matched; hashes,
execution and TinyGo were not separately qualified. A virtual machine was
active. The change did not show a benefit and was discarded. The shared host
lock covered build, tests and capture. Patch, test, samples and audit:
`/tmp/wago-inline-local-u32.patch`, `/tmp/wago-inline-local-u32-test.go`,
`/tmp/wago-inline-local-u32-148.jsonl`, and
`/tmp/wago-inline-local-u32-audit.txt`.

### Current source versus exact main refresh

The source at `3af5ea030726c0d6e390ca6edf04a92347bddee6`, including the
integer-effect and memory-alias handoffs, was compared directly with current
main `266b67c7b947b363c04802c3500a10646dd22984`. Main was confirmed with
`git ls-remote`. Both compile-only probes used Go 1.27.1 on Darwin ARM64,
`GOMAXPROCS=1` and one function worker. The 148 artifact hashes were checked;
each workload had 15 alternating fresh-process pairs. Candidate/main geometric
and arithmetic ratios of workload-median compile time were 0.9894 and 0.9900.
Mean workload-median compile time was 393.4 versus 405.9 microseconds. Mean
workload-median peak process RSS was 6.97 versus 6.91 MiB, with a geometric
ratio of 1.0083. Native image sizes matched for all 148 workloads; this capture
did not compare their bytes or measure execution.

The machine was on AC power, but an active virtual machine consumed about 65%
CPU at the beginning and 115% at the end, with Docker processes also active at
the end. The small timing difference is therefore uncertain. The capture confirms
neither the 30% compile improvement nor the 31% RSS reduction. The host lock
covered build and measurement separately. The 4,440 raw samples and host audit
are `/tmp/wago-direct-main-3af5-148.jsonl` and
`/tmp/wago-direct-main-3af5-audit.txt`.

### Longer current-source weighted CPU profile

On current source `081dc2113` (whose only change from `3af5ea030` is the
preceding measurement note), a Linux ARM64 Go 1.27.1 diagnostic compiled the
same 148 inputs repeatedly with one worker. It used the existing inverse-cold-
latency weights, 40 rounds, and produced 21.59 seconds of CPU samples. In this
profile, the ARM64 body loop accounted for 53.0% cumulative, native peephole
finalization 8.9%, module hints 6.7%, and scalar memory-address lowering 5.7%.
These call stacks overlap and cannot be added. Repeated warm compiles, garbage
collection, the profiler and the weighting differ from fresh-process cold
compilation; the sample shares do not predict a change's cold latency or RSS.

The shared host lock covered build and profiling separately. The host was on AC
power, with a virtual machine and other processes active. The source, weighted
plan, Linux executable, CPU profile and audit are
`/tmp/wago-weighted-profile-long.go`, `/tmp/wago-weighted-profile-plan.tsv`,
`/tmp/wago-weighted-current-linux`, `/tmp/wago-weighted-current-linux.cpu`,
and `/tmp/wago-weighted-current-audit.txt`.

### Reused minimum-memory limit (discarded)

A prototype calculated the maximum allowed dynamic address once for the
existing minimum-memory proof, then compared the existing expression range
against it. It replaced the two calls that previously repeated the declared
minimum, offset and access-size checks. Shared compiler, ARM64 backend and
public runtime tests passed. In 15 paired fresh-process samples across the
148 hash-verified artifacts, Go 1.27.1 on Darwin ARM64 with one worker and
`GOMAXPROCS=1`, candidate/control geometric ratios were 1.0057 for compile
time and 1.0028 for peak RSS. Native image sizes matched; image hashes and
execution were not separately checked. The machine was on AC power and a VM
and browser were active. The small differences are noisy, but show no useful
gain, so the prototype was discarded. This does not rule out broader changes
to the address-lowering path. The shared host lock covered build, tests and
capture. Patch, raw samples and audit: `/tmp/wago-memlimit-prototype.patch`,
`/tmp/wago-memlimit-148.jsonl` and `/tmp/wago-memlimit-audit.txt`.

### Fresh-process decoder descriptor clearing census

The longer repeated-compilation profile attributed 0.82 seconds cumulatively
to clearing retained code and data descriptors (including runtime write-barrier
work). To check whether clearing only populated entries could matter to the
requested cold path, an instrumented Go 1.27.1 Darwin ARM64 public compile
probe recorded descriptor length and capacity on reset for one fresh process
per each of the 148 artifacts. All compiles succeeded. Across the corpus,
code descriptors had 86,632 bytes of length and capacity; data descriptors had
85,440 bytes of each. Neither descriptor type had any case with excess
capacity. Therefore a prefix-only clear would remove no descriptor clearing
in this fresh-process cohort, although the repeated warm profile may have a
different capacity history. This census is instrumented, is not a timing or
RSS measurement, and does not include other scratch storage. The temporary
instrumentation was removed. The shared host lock covered build and capture;
raw per-workload counts are `/tmp/wago-decode-clear-census.jsonl`.

### Host-call type-check setup gate (discarded)

An ARM64 probe skipped the parameter, result and local type checks for the
direct host-call fast path when its earlier admission checks had already
rejected the function. ARM64 backend and public runtime suites passed. In 15
paired fresh-process samples across the 148 hash-verified artifacts, Go 1.27.1
on Darwin ARM64 with one worker and `GOMAXPROCS=1`, candidate/control
geometric ratios were 1.0111 for compile time and 1.0016 for peak RSS. Native
sizes matched; image hashes and execution were not separately checked. An
active virtual machine and other processes make the small timing difference
uncertain. The probe showed no useful gain and was discarded. The shared host
lock covered build, tests and capture. Patch, samples and audit are
`/tmp/wago-host-type-gate.patch`, `/tmp/wago-host-type-gate-148.jsonl` and
`/tmp/wago-host-type-gate-audit.txt`.

### Bounded prepared-entry finalization census

An instrumented Darwin ARM64 Go 1.27.1 compile-only probe counted rounds and
function visits in the existing bounded prepared-entry fixed-point walk. One
fresh process compiled each of the 148 artifacts with one worker and
`GOMAXPROCS=1`; all compiles succeeded. The walk ran in nine workloads, each
for two rounds, and made 686 function visits in total. The `many_funcs` case
accounted for 602 of those visits; the other eight accounted for 84. This is
an instrumented count, not a timing or RSS measurement, and does not bound
the walk's cost on other modules. It shows that replacing this existing walk
alone cannot explain a large cohort-wide gain. Instrumentation was removed;
the shared host lock covered build and capture. Per-workload output is
`/tmp/wago-prepared-census.jsonl`.

### Multiply-add operand reuse probe (discarded)

An ARM64 prototype passed the original operand pointers already obtained by
binary condensation into the multiply-add selector, avoiding its duplicate
arena lookups while keeping subtraction operand order. ARM64 backend and public
runtime tests passed. Fifteen paired fresh-process samples across the 148
hash-verified artifacts, Go 1.27.1 on Darwin ARM64 with one worker and
`GOMAXPROCS=1`, measured candidate/control geometric ratios of 1.0100 compile
and 0.9952 peak RSS; native image sizes matched. Exact images and execution
were not separately qualified. The host was on AC power, but the VM and other
processes were heavily active, so these small mixed differences are uncertain.
The prototype was discarded without claiming a causal regression or gain. The
shared host lock covered build, tests and capture. Patch, samples and audit:
`/tmp/wago-muladd-operands.patch`, `/tmp/wago-muladd-operands-148.jsonl`,
and `/tmp/wago-muladd-operands-audit.txt`.

### Function-wide integer-trap summary (discarded)

An ARM64 prototype recorded an absence-of-integer-division/remainder proof
while the existing byte-backed hint scan decoded instructions. Explicit-bounds
lowering could then skip pending-integer-trap walks for proven functions. It
failed closed for custom instructions and any inlined callee without the proof;
guard-page lowering retained the existing walk. AST-backed hints did not claim
the proof. Backend, public runtime and register-check suites passed, including
a focused check that opcode-looking immediate bytes did not spoil the proof.

Fifteen paired fresh-process samples across 148 hash-verified artifacts,
Go 1.27.1 on Darwin ARM64 with one worker and `GOMAXPROCS=1`, gave
candidate/control geometric ratios of 1.0199 compile and 0.9993 peak RSS.
Native sizes matched. A VM and other processes were active, so small timing
differences are uncertain. Exact image hashes, all inlining/feature profiles,
and execution were not separately qualified. This prototype showed no useful
gain and was discarded; it does not measure a fused validation-and-hint scan.
The shared host lock covered builds, tests and capture. Patch, focused test,
samples and audit are `/tmp/wago-no-integer-div.patch`,
`/tmp/wago-no-integer-div-test.go`, `/tmp/wago-no-integer-div-148.jsonl`, and
`/tmp/wago-no-integer-div-audit.txt`.

### Incremental scalar-admission state (later reverted)

The existing bounded scalar admission walk now keeps its control, operand
height, node-count and work-budget state in one function-local object, with
the same source reader and selection policy. A rejected state cannot resume.
This is preparation for handing decoded instructions from the existing hint
walk into the same admission checks; that handoff is not implemented yet, and
the separate admission walk remains in use.

Shared compiler, ARM64 backend and public runtime tests passed. Native image
hashes matched the preceding branch for all 148 artifacts and two giant-body
fixtures. Fifteen paired fresh-process Darwin ARM64 samples using Go 1.27.1,
one worker and `GOMAXPROCS=1` measured candidate/control geometric ratios of
1.0033 compile and 1.0003 peak RSS. These small differences are uncertain;
execution was not independently measured. The refactor alone does not meet
either performance target. The shared host lock covered builds, tests and
captures; raw samples, summary, image hashes and interference audit are
`/tmp/wago-scalar-admission-state-148.jsonl`,
`/tmp/wago-scalar-admission-state-summary.json`,
`/tmp/wago-scalar-admission-state-parity.jsonl`, and
`/tmp/wago-scalar-admission-state-audit.txt`.

### Hint-to-scalar admission handoff (discarded)

A follow-up prototype fed the incremental admission checks from the existing
serial ARM64 hint scanner and retained only an eligible function summary. The
scalar lowerer then decoded the original body directly; unsupported functions,
parallel hint scans, TinyGo and profiling builds retained the existing path.
This fused hint scanning with scalar admission, not validation or native
emission. Its retained summary sidecar was included in hint storage accounting.

An instrumented differential census found 312 eligible functions across eight
of the 148 artifacts; each summary matched standalone scalar admission. Backend,
public runtime and register-check suites passed. Fifteen paired fresh-process
samples on the 148 hash-verified artifacts, Go 1.27.1 on Darwin ARM64 with one
worker and `GOMAXPROCS=1`, gave candidate/control geometric ratios of 1.0143
for compile and 1.0035 for RSS. `many_funcs`, containing 300 of the eligible
functions, measured a 1.0669 compile ratio. Native sizes matched; byte images,
execution, sidecar lifetime and all feature profiles were not separately
qualified. A VM and other applications were active, so small differences are
uncertain. This particular handoff showed no useful improvement and was
discarded. The preceding admission-state refactor was also reverted rather than
retain an unused seam. These results do not test an integrated function-local
validator, planner and emitter. The shared host lock covered builds, tests and
capture. Patch, differential census, samples, summary and audit are
`/tmp/wago-scalar-hint-fused.patch`, `/tmp/wago-scalar-hint-census.jsonl`,
`/tmp/wago-scalar-hint-fused-148.jsonl`,
`/tmp/wago-scalar-hint-fused-summary.json`, and
`/tmp/wago-scalar-hint-fused-audit.txt`.

### Validator-to-hint call summaries (discarded)

An ARM64 serial prototype gathered bounded, saturating direct-call counts and
loop-call flags per callee during authoritative validation, then passed those
facts to the existing hint scanner. The scanner retained its caller-local
relocation count and optional grow-call collection; parallel or unavailable
validation summaries used the original scanner. This moved bookkeeping but
did not remove the module hint walk or build a call graph.

The first prototype failed the native-size comparison for json-as SIMD: the
validator's reconstructed `else` frame had lost its enclosing-loop flag. A
corrected prototype preserved that flag, added loop/else and invalid-late-body
regressions, and matched the scanner's three call facts for all 148 artifacts in
an instrumented differential run. Wasm, ARM64 backend and public runtime tests
passed; the earlier prototype also passed register-check tests.

In 15 paired fresh-process samples over 148 hash-verified artifacts, Go 1.27.1
on Darwin ARM64 with `GOMAXPROCS=1` and one worker, the corrected eager
prototype measured candidate/control geometric ratios of 1.0034 compile and
1.0005 RSS. A version that lazily allocated the four-byte-per-function target
array on the first local call measured 1.0058 and 1.0008. Native sizes matched
in both corrected captures; exact image hashes, execution, parallel summaries,
and all feature configurations were not separately qualified. A VM and other
processes were active, so the small differences are uncertain. Neither variant
showed a useful gain, and the prototype was discarded. This does not evaluate
a truly fused validation, hint and emission pipeline. The shared host lock
covered builds, tests and captures. Patch, focused backend test, census,
samples and audits are `/tmp/wago-validator-callsummary-prototype.patch`,
`/tmp/wago-validated-calls-arm64-test.go`,
`/tmp/wago-validator-callsummary-census.jsonl`,
`/tmp/wago-validator-callsummary-{fixed,lazy}-148.jsonl`, and matching audits.

### Bounded interval-event handoff (discarded)

An ARM64 serial prototype recorded four-byte local-access and control-boundary
events in the existing function hint walk. The regional allocator replayed
them instead of decoding the function again; unsupported and parallel paths
retained the old scan. Recording was capped at 16,384 events and 1,024
function ranges per module, and overflow discarded the current function's
partial events before falling back. Both side-array capacities were charged to
hint scratch. This was a bounded planning summary, not a complete instruction
representation.

ARM64 backend, public runtime and register-check suites passed. A differential
test compared access lists and wide-loop scores with the original scan, and a
separate test checked cap rollback. An instrumented corpus census recorded
9,955 replayed events in eight functions across six of the 148 artifacts.
Across workloads, mean retained event/range capacity was 1,220 bytes and the
maximum was 32,960 bytes; instrumentation changes the build and these are
capacity diagnostics, not RSS.

Fifteen paired fresh-process samples across 148 hash-verified artifacts, Go
1.27.1 on Darwin ARM64 with `GOMAXPROCS=1` and one worker, measured
candidate/control geometric ratios of 1.0039 compile and 0.9990 peak RSS.
PCRE2 and yyjson compile ratios were 1.0119 and 1.0057; native sizes matched.
Exact native hashes, execution, cap-wide concurrency and all feature profiles
were not separately qualified. A VM and other processes were active, so the
small timing differences are uncertain. This version showed no useful
aggregate gain and was discarded. The shared host lock covered builds, tests
and capture. Patch, tests, census, samples, summary and audit are
`/tmp/wago-interval-handoff.patch`, `/tmp/wago-interval-handoff-test.go`,
`/tmp/wago-interval-handoff-census.jsonl`,
`/tmp/wago-interval-handoff-148.jsonl`,
`/tmp/wago-interval-handoff-summary.json`, and
`/tmp/wago-interval-handoff-audit.txt`.

### Coverage-guided host code locality (diagnostic only)

Go coverage for compiling tiny-add and PCRE2 reached 285 and 887 ARM64
backend functions respectively. Coverage also includes startup and shutdown,
changes the binary, and does not itself measure RSS. Temporary Go overlays
moved covered declarations to the start of their packages to test whether
linked host code locality is material. These overlays are not proposed source
changes: the broad backend overlay alone combines 883 functions into a
28,074-line file. It does not change the intended Wasm lowering.

On 148 hash-verified artifacts, Go 1.27.1 on Darwin ARM64 with one worker and
`GOMAXPROCS=1`, fresh-process paired captures against branch build `3af5ea030`
showed the following candidate/control geometric ratios. These are against
the branch, not exact main. The VM and other processes were active.

| Temporary layout | Pairs | Compile | Peak RSS |
| --- | ---: | ---: | ---: |
| 278 tiny-add-covered backend functions | 15, then 15 | 0.9864, 0.9904 | 0.9801, 0.9802 |
| 883 PCRE2-covered backend functions | 9, then 15 | 0.9500, 0.9460 | 0.9630, 0.9630 |
| Backend plus covered validator functions | 9 | 0.9242 | 0.9434 |
| Backend, validator and frontend covered functions | 9, then 15 | 0.9088, 0.9133 | 0.9321, 0.9318 |
| Covered whole files reordered by coverage count | 9 | 0.9749 | 0.9814 |

All compared native image sizes matched. This is not exact-image or execution
parity, and build overlays can also change Go initialization order; no broad
correctness or feature-profile claim is made. The first combined capture
incorrectly labels its baseline revision as main; the baseline binary hash
matches the `3af5ea030` branch binary, as does the correctly labeled repeat.
Candidate revision labels identify the source commit before temporary overlays,
not an exact committed candidate tree. The whole-file version reordered 213
files without merging them, but retained much less of the apparent benefit.
This suggests useful host code locality while leaving the practical mechanism
and its correctness unresolved. The shared host lock covered builds and
captures. Raw captures and summaries are `/tmp/wago-hot-coverage{,-repeat}-148.jsonl`,
`/tmp/wago-hot-pcre{,-repeat}-148.jsonl`, `/tmp/wago-hot-pcre-wasm-148.jsonl`,
`/tmp/wago-hot-all{,-repeat}-148.jsonl`, and
`/tmp/wago-whole-file-layout-148.jsonl`, with adjacent summary JSON files.

#### Per-source-file split

A further overlay kept each covered function associated with its original
source file instead of concatenating hundreds of functions. It split the
covered declarations into early-sorting companion files, left all `init`
functions in their original files, and retained the original files' build
constraints in the companion files. This still changes roughly 210 source
files and creates as many companion files; it is a diagnostic, not yet an
accepted source layout. Functions were selected from PCRE2 coverage, not from
a proof that they are hot across all applications.

Against branch build `3af5ea030`, nine and then fifteen paired fresh-process
samples of the same 148 artifacts measured compile geometric ratios 0.9167 and
0.9190 and peak RSS geometric ratios 0.9336 and 0.9339. The host was on AC power
but a VM and other processes were active. Before restoring the companion-file
build constraints, the native image SHA-256 and size matched the unmodified
branch on all 148 artifacts; those ARM64 constraints do not select different
files on this host, but the tested and constraint-restored overlays are not
the identical source text. ARM64 backend, Wasm validator and public runtime
package tests passed with the constraint-restored overlay. These comparisons
are not direct comparisons against main and do not establish execution parity
or behavior across other build configurations. Raw captures, audits, summaries
and exact-image results are `/tmp/wago-split-hot{,-repeat}-148.jsonl`,
`/tmp/wago-split-hot{,-repeat}-audit.txt`, adjacent summaries, and
`/tmp/wago-split-hash-148.json`.
The repository-wide Go 1.27 run passed every reported package except
`cli/manager/internal/standalone`, whose TinyGo subprocesses reported that
Go 1.27 is unsupported. Its full log is `/tmp/wago-split-hot-test.log`; a
separate supported-toolchain rerun was started with the overlay propagated
through `GOFLAGS`.
The standalone package subsequently passed under Go 1.25.8 with the overlay
propagated through `GOFLAGS`; the log is `/tmp/wago-split-hot-tinygo-test.log`.
Cross-builds also passed for Linux ARM64, Linux AMD64 and the Darwin ARM64
`wago_no_gc` profile. A new build from the constraint-preserving overlay was
compared directly against main `266b67c7b947b363c04802c3500a10646dd22984`
(the current remote main), with 15 pairs per workload. Its compile geometric
ratio was 0.9069 and peak RSS ratio was 0.9417; absolute mean RSS was 6.53 MiB
versus main's 6.93 MiB. All image sizes matched. A VM used nearly 300% CPU at
the start and other system processes were active, so timing is contaminated;
this is not a clean timing qualification. The capture and audit are
`/tmp/wago-split-hot-v-main-148.jsonl` and
`/tmp/wago-split-hot-v-main-audit.txt`. Execution-oracle comparison is separate.

#### Compiler-only source layout

The retained experiment applies the per-source split to the ARM64 backend and
Wasm validator, leaving the public runtime frontend in its existing layout.
Companion files named `aaa_hot_<original>.go` contain selected commonly reached
compiler functions from the corresponding original file. Their early file
ordering groups host compiler code; this depends on the current Go toolchain's
layout behavior and must be remeasured as the toolchain evolves. Keep each
companion's build constraints synchronized with its original file, keep `init`
functions in their original files, and preserve function behavior when moving
or editing code. This source organization is not a new intermediate
representation or a claim about particular Wasm programs.

Fifteen fresh-process pairs per artifact compared the on-disk source with
exact main `266b67c7b947b363c04802c3500a10646dd22984`: compile geometric
ratio 0.9218 and peak RSS ratio 0.9553, with mean RSS 6.62 versus 6.93 MiB.
Native image SHA-256 and length matched the previous branch for all 148
artifacts. The VM and other processes remained active, so timing is not an
isolated measurement. Source ARM64 backend, validator, and public runtime
package tests passed, as did Linux ARM64 and AMD64 cross-builds and the
`wago_no_gc` build. Earlier, the broader constraint-preserving overlay passed
all Go 1.27 packages except standalone, where TinyGo rejected Go 1.27; the
standalone package passed under Go 1.25.8 with overlay in `GOFLAGS`. That
broader-overlay result is not a separate full-suite result for these files.

The source execution screen ran all 148 exact artifact oracles against main,
with five paired launches and nine samples each: all passed, with candidate/
main geometric and arithmetic mean timing ratios of 1.0109 and 1.0139. Thirteen
slower outliers plus tiny and host-call controls were repeated with 30 launches
and 30 samples; only QOI's interval excluded parity in that repeat. A further
60-by-60 QOI repeat measured 0.9943 with interval [0.9822, 1.0065]. These
repeats narrow observed outliers but do not establish parity for every possible
workload or eliminate the effect of machine activity. Raw compile capture,
audit, execution screen, outlier repeat and QOI repeat are respectively
`/tmp/wago-split-source-v-main-148.jsonl`,
`/tmp/wago-split-source-v-main-audit.txt`,
`/tmp/wago-split-source-v-main-exec/`,
`/tmp/wago-split-source-v-main-exec-outliers/`, and
`/tmp/wago-split-source-v-main-qoi/`.
The separate synthetic two-giant-function capture (15 pairs) measured 126.7 ms
and 15.03 MiB on the source candidate versus 141.1 ms and 46.13 MiB on main.
This is one synthetic case and must not be substituted for the corpus mean.
Capture and audit are `/tmp/wago-split-source-v-main-giant.jsonl` and
`/tmp/wago-split-source-v-main-giant-audit.txt`.

First-call was measured separately using the same adapter's `first-call`
scenario, which instantiates a fresh instance before each measured call.
All 148 artifact oracles passed in the five-launch, nine-sample screen;
candidate/main timing ratios were 1.0287 geometric and 1.0573 arithmetic.
Thirteen slower screen outliers and tiny-add were repeated with 30 launches
and 30 samples. A further 60-by-60 repeat against main measured integer square
root at 1.0168 [1.0099, 1.0237], fastfloat at 1.0217 [0.9990, 1.0455],
and Fibonacci at 1.5161 [1.0180, 2.2333]. The Fibonacci calls averaged only
about 200 ns and their paired ratios were highly variable. A separate
60-by-60 comparison against the preceding branch measured integer square root
at 1.0051 [0.9994, 1.0109], fastfloat at 1.0176 [0.9899, 1.0517], and
Fibonacci at 1.5213 [0.9889, 2.2014]. These observations leave first-call
parity unresolved. They are not fresh compile-process RSS and do not alter the
steady-execution result. Captures are `/tmp/wago-split-source-v-main-first-call/`,
`/tmp/wago-split-source-v-main-first-call-outliers/`,
`/tmp/wago-split-source-v-main-first-call-focus/`, and
`/tmp/wago-split-source-v-branch-first-call-focus/`. The runner was adapted
from the steady cohort driver solely to request the adapter's first-call
scenario and is `/tmp/wago-first-call-runner.py`.
A same-binary first-call control then ran the identical main executable in
both roles, with 60 launches and 60 samples. It reported a Fibonacci ratio of
1.9151 [1.1724, 2.8786] despite identical binaries. The harness averages
per-launch ratios, and this nanosecond-scale result is too unstable to support
the apparent Fibonacci regression above. The same-binary integer-square-root
control was 0.9997 [0.9923, 1.0069]; it does not explain the separate 1.0168
candidate/main observation. Raw control: `/tmp/wago-first-call-self-control/`.

A fresh-process pre-compile check rebuilt the same lean caller after the
compiler-only source split. Across the 148 hash-verified artifacts, fifteen
paired before/after samples per workload at `GOMAXPROCS=1` measured mean
workload-median peak RSS of 5.286 MiB immediately before `Compile` and
6.613 MiB after it. The switch, input reading and configuration are the same
within this binary; this is a caller-specific measurement, not a universal
Go floor. It shows that meeting 31% below the measured main mean of about
6.93 MiB requires reducing fixed process footprint as well as compile-time
scratch for this caller. The VM and other processes remained active. Raw data,
probe and audit are `/tmp/wago-split-source-floor-148.jsonl`,
`/tmp/wago-split-source-floor`, and `/tmp/wago-split-source-floor-audit.txt`.

### Startup coverage and heap attribution diagnostics

A temporary Go coverage build of the pre-compile probe reached 46 Wago
functions for tiny-add before calling `Compile`, including 21 in the
optimization catalog, 13 in the public runtime package, and six in the ARM64
backend. Coverage instrumentation changes the executable and neither function
counts nor reachability measure RSS. An overlay moved 21 reached optimization
functions and 11 non-`init` runtime functions into per-source early companion
files, retaining build constraints. Fifteen paired fresh-process samples of the
148 artifacts against the current source measured compile and RSS geometric
ratios of 1.0090 and 1.0006. Separate nine-pair screenings gave 1.0037 and
0.9975 for optimization alone, and 1.0132 and 0.9993 for runtime alone. Native
image sizes matched; exact bytes and execution were not qualified. The small
mixed differences, possible interference, and source churn do not support
retaining these layouts. Coverage output, overlays, captures and audits are
`/tmp/wago-floor-cov-func.txt`, `/tmp/wago-floor-{layout,optimization,runtime}.json`,
`/tmp/wago-floor-{layout,optimization,runtime}-148.jsonl` and corresponding
audit files.

A separate instrumented tiny-add startup probe used Go 1.27.1 with
`GODEBUG=memprofilerate=1` and profiled before compiling, after reading the
artifact and constructing its runtime config. Before a forced GC it reported
110,336 bytes `HeapAlloc`, 598,016 `HeapInuse`, 196,608 `StackInuse`, and
337 allocations. Its post-GC profile attributed 83,704 live bytes in total,
including 18,432 flat bytes to catalog construction and 6,616 flat bytes to
the default optimization snapshot. Profiling, the extra imports and forced GC
change process behavior and layout; heap bytes, reserved heap, resident pages,
and peak RSS are different metrics. This single diagnostic does not establish
the savings of removing any code, but it indicates that live application heap
alone is much smaller than the observed multi-MiB process footprint. The
shared lock covered the build and diagnostic run. Sources and output are
`/tmp/wago-startup-heap.go`, `/tmp/wago-startup-memstats.json`,
`/tmp/wago-startup-heap.pprof`, and `/tmp/wago-startup-{heap,alloc}-top.txt`.

#### Fresh-process first-call correction

The earlier first-call screen above mixed the first call in a newly launched
process with first calls on subsequent fresh instances. For example, the
same-binary Fibonacci control had median first samples of approximately
5.4–5.6 microseconds while later samples in a process were much shorter. The
reported per-launch mean and raw-ratio average are therefore not a clean
process-cold first-call estimate.

A separate capture ran one `first-call` sample per fresh process, 30 alternating
pairs per artifact, across the 148 exact oracles. For each workload, the median
of the paired log ratios was used, followed by arithmetic and geometric means
across workload ratios. Candidate/main measured 1.0225 arithmetic and 1.0221
geometric; all oracles passed. An identical-main-binary control measured
0.9996 and 0.9995. A separate direct comparison of the committed split against
its pre-split branch measured 0.9969 and 0.9967, and the pre-split branch versus
main measured 1.0222 and 1.0217. Thus the observed approximately 2.2% mean
cold-first-call difference versus main predates the source split in these
captures. Per-workload intervals are exploratory and do not correct for
multiple comparisons; host activity and separate capture batches limit causal
interpretation. This remains an execution-parity concern to investigate.
Captures are `/tmp/wago-split-source-v-main-process-first-call/`,
`/tmp/wago-process-first-full-self-control/`,
`/tmp/wago-split-source-v-branch-process-first-call/`, and
`/tmp/wago-branch-v-main-process-first-call/`. The verification and median-log
analysis script is `/tmp/wago-process-first-summarize.py` with matching summary
JSON files under `/tmp/wago-process-first*-summary.json`.

### Cold invocation locality

A lineage screen compared selected pre-split checkpoints. A full 148-artifact
follow-up compared adjacent revisions `5d3aafd71` and `6f762f0be` with one
first call per fresh process and 30 pairs per workload. The median paired
workload ratios averaged 1.0182 geometrically and 1.0187 arithmetically for
`5d3aafd71` over `6f762f0be`. Every result oracle passed. All 148 native-image
SHA-256s and lengths matched. An instrumented code-capacity census at
`5d3aafd71` observed a maximum initial capacity of 712,048 bytes; no workload
qualified for the new 8 MiB Darwin file-backed streaming path. This narrows
the regression to host or common-path effects; it does not identify a single
cause. Coverage and timing builds differ, and machine activity remained.
Captures and census are `/tmp/wago-firstcall-5d-v-6f-full/`,
`/tmp/wago-firstcall-image-adjacent-148.json`, and
`/tmp/wago-code-cap-census-148.json`.

A coverage probe reset counters immediately before tiny-add's first invocation
and found 17 reached functions in the core runtime and public runtime package.
Coverage instrumentation changes code and is only a locality guide. The
source refactor moves those functions to early-sorting, per-source companion
files, keeping their original build constraints and leaving `init` functions
in place. Keep companion constraints aligned with their originals when editing.
The functions and call semantics do not change.

On the resulting on-disk source, 15 paired fresh-process compile samples per
artifact versus exact main `266b67c7b947b363c04802c3500a10646dd22984` gave
compile geometric ratio 0.9186 and peak RSS ratio 0.9532; mean RSS was 6.61
versus 6.93 MiB. Thirty fresh-process first-call pairs per artifact measured
1.0042 geometric and 1.0044 arithmetic mean workload ratios versus main; all
oracles passed. Four first-call outliers whose exploratory intervals excluded
parity were repeated with 100 pairs; all included parity or favored the
candidate. The full steady screen passed all 148 oracles, at geometric and
arithmetic mean ratios of 1.0052 and 1.0060. Longer repeats narrowed its
outliers; the remaining Durbin and temporal-denoise cases included parity in a
60-launch, 60-sample repeat. These intervals do not establish parity for every
workload or correct for multiple comparisons. The VM and other processes were
active, so timing is not isolated.

All 148 native-image hashes and lengths matched the preceding branch. Runtime,
public API and ARM64 backend tests passed, as did Linux ARM64 and AMD64 builds
and a `wago_no_gc` build. The broad overlay's 15-pair compile capture versus
the preceding branch was 1.0029 compile and 0.9978 RSS; first-call improved
from the preceding branch on the full cohort (0.9821 geometric ratio). The
full steady screen of the overlay had 1.0164 geometric and 1.0202 arithmetic
ratios; its longer repeated outliers included parity. Raw source captures are
`/tmp/wago-invoke-source-v-main-compile-148.jsonl`,
`/tmp/wago-invoke-source-v-main-first-call/`,
`/tmp/wago-invoke-source-v-main-first-call-focus/`,
`/tmp/wago-invoke-source-v-main-steady/`,
`/tmp/wago-invoke-source-v-main-steady-outliers/`, and
`/tmp/wago-invoke-source-v-main-durbin/`. Capture labels reference the parent
commit because the measured source changes were uncommitted at capture time.

### Post-layout dispatcher screen (discarded)

The earlier reference/prefixed-opcode dispatcher split was reapplied as a
build overlay after the compiler and invocation source-layout changes. It
moves the existing rare opcode cases behind a non-inlined helper without
intentionally changing lowering. Fifteen paired fresh-process samples for the
148 artifacts versus the source at `756caa8c8` measured a 0.9926 geometric
compile ratio and 1.0044 peak-RSS ratio; native image sizes matched. No exact
image, execution, or correctness qualification was done. These small mixed
results are sensitive to Go binary layout and concurrent host activity and do
not advance the RSS target, so the overlay was discarded. The shared lock
covered build and capture. Overlay, capture, summary, and audit are
`/tmp/wago-outline-post-layout.json`,
`/tmp/wago-outline-post-layout-148.jsonl`,
`/tmp/wago-outline-post-layout-summary.json`, and
`/tmp/wago-outline-post-layout-audit.txt`.
The committed invocation source also passed the focused standalone TinyGo
machine-code and integer-entry profile tests under Go 1.25.8; this is not a
full TinyGo suite. Log: `/tmp/wago-invoke-source-tinygo-tests.log`.

### Simple scalar hint-scan census

An instrumented ARM64 hint scanner counted visits whose opcodes were limited
to local get/set/tee, integer constants, numeric instructions `0x45..0xc4`,
and the final end opcode. This is a deliberately narrow candidate class for
reconstructing hints from validator facts, not an implemented or correctness-
qualified handoff. One fresh process compiled each of the 148 hash-verified
artifacts, with `GOMAXPROCS=1` and one worker. The census reported 318 such
visits among 833 scanner visits; 300 were in `wago/many_funcs/run`. The simple
visits covered 2,123 reader bytes out of 715,319 across all reported visits,
and all had at most two locals. These are scanner visit and reader-byte counts,
not instruction counts, compile times, RSS, or a count of unique functions.
Instrumentation changes the binary. The narrow class does not justify adding
per-instruction validator bookkeeping as a general solution; a broader fused
consumer remains untested. The shared host lock covered build and capture.
Overlay, driver, and raw output are `/tmp/wago-hint-simple-census.json`,
`/tmp/wago-hint-simple-census.py`, and `/tmp/wago-hint-simple-census-148.json`.

### Selector admission probe (discarded)

A temporary ARM64 overlay checked the existing loop, type, depth and opcode
prerequisites before entering the linear-integer-tree recipe, and checked the
existing opcode prerequisites before the inverted-logical and shifted-register
recipes. It did not intentionally alter their order or accepted cases. Fifteen
paired fresh-process samples for 148 hash-verified artifacts, one worker and
`GOMAXPROCS=1`, measured candidate/control geometric ratios of 0.9971 compile
and 1.0007 peak RSS. Native sizes matched. Exact image bytes, correctness and
execution were not qualified; an active VM and other host work limit precision.
The small mixed result did not justify retaining duplicate admission checks.
The shared host lock covered build and capture. Overlay, capture, summary and
audit are `/tmp/wago-selector-admission.json`,
`/tmp/wago-selector-admission-148.jsonl`,
`/tmp/wago-selector-admission-summary.json`, and
`/tmp/wago-selector-admission-audit.txt`.

The scanner census was repeated with two wider candidate opcode sets. Adding
scalar memory accesses, floating constants, drop and select yielded 333 of 833
visits and 9,964 of 715,319 reader bytes (about 1.4%). Also allowing structured
control, branches and return yielded 508 visits and 126,150 bytes (about
17.6%). The latter includes PCRE2, yyjson and other substantial functions, but
is only an opcode-set census: it does not construct local scores, loop weights,
branch-hint effects, edge state, trap ordering, or exact scanner output.
Consequently it neither establishes that those visits can be skipped nor
measures a speedup. The shared lock covered both builds and captures; raw
outputs are `/tmp/wago-hint-broad-census-148.json` and
`/tmp/wago-hint-control-census-148.json`, with matching temporary overlays.

### Current Darwin weighted profile diagnostic

A Go 1.27.1 Darwin ARM64 diagnostic repeatedly compiled the recorded 148
artifacts using the existing inverse-cold-latency weighted plan, 40 rounds,
`GOMAXPROCS=1` and one worker. The profile reported 15.80 seconds of samples
in 17.96 seconds elapsed, including 39.75% flat in `runtime.kevent`, 15.57%
in `syscall.rawsyscalln`, 11.96% in `runtime.madvise`, and 11.20% in inlined
`encoding/binary.PutUint32`. This is repeated warm compilation with profiling,
not fresh-process cold latency or independent phase attribution; the large
runtime/syscall shares make it unsuitable for ranking source changes by their
reported percentage. A VM was heavily active and Docker and other processes
were active, so the capture is not an isolated timing measurement. The shared
lock covered build and profiling separately. The plan, source, executable,
profile, top report and audit are `/tmp/wago-weighted-profile-plan.tsv`,
`/tmp/wago-weighted-profile-long.go`, `/tmp/wago-weighted-layout-profile`,
`/tmp/wago-weighted-layout.cpu`, `/tmp/wago-weighted-layout-top.txt`, and
`/tmp/wago-weighted-layout-audit.txt`.

### Broader coverage-guided compiler locality

A coverage-instrumented public compile probe ran once on each of the 148
hash-verified artifacts. It reported 1,528 reached ARM64 backend and Wasm
validator functions; 350 were outside the existing early compiler files.
Fifteen of those were reached by at least 25 artifacts, and 119 by at least 10.
Coverage instrumentation changes the executable, and function reach is not a
measurement of compile time or RSS. Two temporary per-source overlays moved
13 eligible functions at the first threshold and 114 at the second, retaining
source build constraints and leaving `init` functions in place. Nine-pair
screens against the preceding branch measured compile/RSS geometric ratios of
0.9699/0.9944 and 0.9790/0.9929 respectively. A 15-pair repeat of the smaller
overlay measured 0.9757/0.9946. The larger overlay was not retained.

The selected on-disk source moves those 13 functions into seven
`aaa_common_<original>.go` companions that sort before the existing hot group.
Keep their build constraints aligned with the original files. Fifteen paired
fresh-process compiles per artifact against exact main
`266b67c7b947b363c04802c3500a10646dd22984` measured compile and peak-RSS
geometric ratios of 0.9061 and 0.9485; mean RSS was 6.57 versus 6.93 MiB.
The source-build first-call capture used one measured call per process and 30
pairs per artifact: median paired workload ratios averaged 1.0075 geometric
and 1.0078 arithmetic versus main. All oracles passed. Eleven slower cases
were repeated with 100 pairs; two 200-pair follow-ups for JSON serialization
and FFT remained about 1% slower, while the CRC follow-up included parity.
This is near, but not exact, first-call parity.

The five-launch, nine-sample steady screen passed all 148 oracles and measured
1.0043 geometric and 1.0048 arithmetic candidate/main ratios. All selected
slower outliers and controls had intervals including parity in a 30-launch,
30-sample repeat. These exploratory intervals do not correct for multiple
comparisons. VM and other host activity limit timing precision. All 148 native
image SHA-256s and lengths matched the earlier branch. ARM64 backend, Wasm
validator and public API tests passed, as did Linux ARM64 and AMD64 builds and
`wago_no_gc`. TinyGo 0.41.1 with Go 1.25.8 built the public compiler probe
and compiled tiny-add. A separate two-giant-function case measured 119.6 ms
and 14.98 MiB versus main's 135.6 ms and 45.83 MiB in 15 pairs; it is not a
substitute for cohort results. The shared lock covered builds and captures.

Coverage, overlays, captures, summaries and audits are under
`/tmp/wago-corpus-coverage/`, `/tmp/wago-union-{10,25}*`, and
`/tmp/wago-union-source-v-main-*`. The measured candidate was uncommitted at
capture time, so the recorded candidate revision label names its parent. The
first-call summarizer was validated against these captures; it checks recorded
adapter results and cohort identities but does not rerun the oracles.

### Small native-image reservation probe (discarded)

A temporary ARM64 overlay rounded positive native-image capacity estimates below
1,024 bytes up to 1,024. A preceding instrumented census and native-size
capture showed that five cohort images exceeded their initial estimates, while
131 estimates were below 16 KiB; the compared captures had different binary
layouts and this is a sizing diagnostic, not allocation or RSS attribution.
Fifteen paired fresh-process samples across 148 artifacts measured
candidate/control geometric ratios of 0.9995 compile and 1.0024 peak RSS.
A 100-pair repeat of the five initially undersized cases measured a 0.9973
compile geometric ratio and unchanged RSS, with mixed per-workload results.
Native image sizes matched; exact bytes, correctness and execution were not
qualified. The VM and other processes were active. This did not establish a
useful cohort-wide gain or RSS reduction, so it was discarded. The shared lock
covered build and captures. Overlay, captures and audits are
`/tmp/wago-small-image-reserve.json`,
`/tmp/wago-small-image-reserve-148.jsonl`,
`/tmp/wago-small-image-reserve-focus.jsonl`, and matching audit files.

### Shared integer-map prefix probe (discarded)

An ARM64 overlay combined the bounded source-prefix screens for the integer
load-map and integer word-map loop recipes. It kept separate work counters,
stored the word-screen result until after load-map emission, and retained the
original second eligibility check and fallback if its work budget changed.
The prototype was not fully correctness-qualified: exact malformed-input,
feature-policy, work-budget and native-image parity tests were not run.
Fifteen paired fresh-process samples over 148 hash-verified artifacts, one
worker and `GOMAXPROCS=1`, measured candidate/control geometric ratios of
1.0010 compile and 0.9982 peak RSS; native sizes matched. The active VM and
other host activity limit precision. This small mixed result did not justify
retaining the extra planning code. The shared lock covered the build and
capture. Overlay, source, capture, summary and audit are
`/tmp/wago-shared-map.json`, `/tmp/wago-shared-map-helper.go`,
`/tmp/wago-shared-map-148.jsonl`, `/tmp/wago-shared-map-summary.json`, and
`/tmp/wago-shared-map-audit.txt`.

The current branch was also profiled on Linux ARM64 using the existing
inverse-cold-latency weighted plan, 40 repeated rounds and one worker. Of
21.19 seconds of samples, `bodyLoop` accounted for 53.85% cumulatively,
`opBlock` 11.51%, `finalizePeepholes` 9.96%, and `scanExpr` 5.47%; these
stacks overlap. Repeated warm compilation in a container with profiling is not
fresh-process Darwin latency, peak RSS, or a direct estimate of savings.
The first attempt lacked the read-only artifact-cache mount and failed before
profiling; the corrected run completed under the shared lock. Raw profile,
report and audit are `/tmp/wago-current-layout-linux.cpu`,
`/tmp/wago-current-layout-linux-top.txt`, and
`/tmp/wago-current-layout-linux-profile-audit2.txt`.

### Function-wide word-map hint probe (discarded)

An ARM64 overlay used two spare hint bits to record whether the byte-backed
hint walk saw any opcode required by the integer-word-map prefix. The loop
emitter skipped that recipe only when the scan was known complete and the
function was not being inlined; unknown paths retained the old scan. This is
a function-level rejection hint, not a per-loop proof. The prototype was not
fully correctness-qualified: AST and inline cases, malformed input, exact native
images and execution were not separately checked. Fifteen paired fresh-process
samples over 148 hash-verified artifacts, one worker and `GOMAXPROCS=1`,
measured candidate/control geometric ratios of 1.0026 compile and 1.0029 peak
RSS; native sizes matched. An active VM and other processes limit precision.
The mixed result did not justify adding a check to every scanned instruction,
so the overlay was discarded. The shared lock covered build and capture.
Overlay, generator, capture, summary and audit are
`/tmp/wago-wordmap-proof.json`, `/tmp/wago-wordmap-proof-gen.py`,
`/tmp/wago-wordmap-proof-148.jsonl`, `/tmp/wago-wordmap-proof-summary.json`,
and `/tmp/wago-wordmap-proof-audit.txt`.

### Bounded finalizer store/load sites

The ARM64 native finalizer now records up to 64 adjacent stack store/load
candidate offsets during its existing branch-target scan, then applies the
same forwarding recipe at those offsets. Earlier passes do not introduce frame
loads or stores. If the site list or 32-bit offset cannot represent a candidate,
the finalizer falls back to its original whole-function forwarding walk. The
fixed list costs 256 bytes of local scratch; it is not a measurement of process
RSS. A differential test checks the old full walk against the bounded path
with 32- and 64-bit accesses, branch-targeted loads, and 0, 1, 63, 64, 65 and
130 candidate sites, including overflow.

Two overlay captures against the preceding branch, each with 15 fresh-process
pairs per artifact, measured candidate/control geometric compile ratios 0.9942
and 0.9952 and peak-RSS ratios 1.0000 and 1.0001. The source build compared
with exact main `266b67c7b947b363c04802c3500a10646dd22984` at 0.9036
compile and 0.9482 peak RSS; mean RSS was 6.57 versus 6.93 MiB. All 148 native
image hashes and lengths matched the preceding branch, as did both giant-body
images. A separate 15-pair two-giant-function capture measured 122.2 ms and
14.97 MiB versus main's 140.3 ms and 46.17 MiB; it is not a cohort result.

All 148 steady and process-cold first-call oracles passed against main. The
initial steady screen averaged 1.0052 geometric and 1.0068 arithmetic; all
selected slower outliers and controls included parity in a 30-by-30 repeat.
Thirty first-call pairs per workload averaged 1.0034 geometric and 1.0037
arithmetic. A 100-pair repeat of flagged first-call cases included parity
except JSON serialization, which measured 1.0118 [1.0044, 1.0262]. These
intervals are exploratory and do not correct for multiple comparisons. VM and
other host activity limit precision.

ARM64 backend and public runtime tests passed, including the focused full-scan
comparison; ARM64 register-check tests and Linux ARM64 and AMD64 builds passed.
TinyGo 0.41.1 with Go 1.25.8 built the public compiler probe and compiled
tiny-add. The shared lock covered builds, tests and captures. Raw captures,
summaries and audits are `/tmp/wago-finalizer-sites{,-repeat}-148.jsonl`,
`/tmp/wago-finalizer-source-v-main-148.jsonl`,
`/tmp/wago-finalizer-source-v-main-first-call/`,
`/tmp/wago-finalizer-source-v-main-first-outliers/`,
`/tmp/wago-finalizer-source-v-main-steady/`,
`/tmp/wago-finalizer-source-v-main-steady-outliers/`, and
`/tmp/wago-finalizer-source-v-main-giant.jsonl`. Candidate revision labels on
captures identify the parent commit because the source was uncommitted then.

### Bounded common-exit compare sites (discarded)

A follow-up ARM64 overlay recorded up to 64 possible common-exit compare
roots in the existing finalizer scan and reused them in the same rewrite order,
falling back to the original full walk on overflow. Fifteen paired
fresh-process samples over the 148 hash-verified artifacts measured
candidate/control geometric ratios of 1.0050 compile and 0.9996 peak RSS;
native sizes matched. The candidate reserved another 256 bytes of local
site storage. Exact images, malformed-input behavior, overflow tests and
execution were not separately qualified. VM and other host activity limit
precision. The small mixed result did not justify retaining the extra state.
The shared lock covered build and capture. Overlay, capture, summary and audit
are `/tmp/wago-exit-sites.json`, `/tmp/wago-exit-sites-148.jsonl`,
`/tmp/wago-exit-sites-summary.json`, and `/tmp/wago-exit-sites-audit.txt`.

### Common-path regrouping (discarded)

A refreshed per-artifact coverage census ran the public compile probe once on
each of the 148 hash-verified artifacts. Two temporary overlays moved reached
ARM64 backend and Wasm validator functions ahead of the existing early group,
keeping source build constraints and leaving `init` functions in place. The
first selected functions reached by all 148 workloads (302 functions moved);
the second selected functions reached by at least 140 (577 moved). Coverage
instrumentation changes the binary, and per-workload reach is not CPU time or
RSS.

Nine paired fresh-process samples per workload against the preceding source
measured compile/RSS geometric ratios of 0.9976/0.9959 and 0.9987/1.0033,
respectively. Native sizes matched; exact image hashes, execution and broad
correctness were not qualified. The VM and other processes were active, so
these small differences are uncertain. Neither variant justified the source
churn or materially advanced the targets. The shared lock covered builds and
captures. Coverage, overlays, samples, summaries and audits are under
`/tmp/wago-common-coverage/`, `/tmp/wago-common-{148,140}.json`, and
`/tmp/wago-common-{148,140}-screen*`.

### Repeated-store indirect scan reuse (discarded)

A temporary ARM64 overlay omitted the repeated-store pass's indirect-branch
scan when native compaction was disabled, relying on the finalizer's earlier
scan, which returns upon finding an indirect branch. Compaction retained the
original scan. This was a performance screen, not a completed proof that every
intervening rewrite preserves the absence of indirect branches. Fifteen paired
fresh-process samples across the 148 hash-verified artifacts measured a 0.9974
candidate/control geometric compile ratio and a 1.0023 peak-RSS ratio; native
image sizes matched. Exact native bytes and execution were not qualified. The
machine was on AC power, with a VM and other processes active. Given the small,
mixed result, the overlay was discarded without correctness qualification. The
shared host lock covered build and capture. Raw samples and overlay are
`/tmp/wago-finalizer-reuse-indirect-148.jsonl` and
`/tmp/wago-finalizer-reuse-indirect.json`; the candidate revision label names
its parent plus an overlay, not an exact committed tree.

### Dropping decoder descriptor arrays (discarded)

A temporary overlay released code and data descriptor arrays when returning
compiler decode scratch instead of clearing and retaining them; pointer-free
compact-data scratch kept its existing retention policy. Fifteen paired fresh
processes per artifact over the 148 hash-verified workloads measured a 1.0014
candidate/control geometric compile ratio and a 1.0001 peak-RSS ratio; native
sizes matched. The machine was on AC power, with a VM, Docker and other work
active. Exact native bytes, correctness, repeated-compile allocation and warm
performance were not qualified. The cold screen did not justify sacrificing
reuse, so the overlay was discarded. The shared host lock covered build and
capture. Raw samples and overlay are
`/tmp/wago-drop-decode-descriptors-148.jsonl` and
`/tmp/wago-drop-decode-descriptors.json`; the candidate label identifies the
parent and an overlay rather than an exact committed tree.

### Local-hint consumer extraction

The ARM64 hint scanner now separates decoded local get/set/tee updates from the
byte reader. The consumer receives the decoded index, prior-op context, control
depth, weight and byte offset explicitly. This is a preparatory seam; validation
still does not call it, and neither the hint scan nor its decoding is removed.
A temporary overlay passed the Wasm, ARM64 backend and public runtime suites.
Fifteen paired fresh-process samples across 148 hash-verified artifacts measured
candidate/control geometric compile and RSS ratios of 0.9992 and 1.0027; native
sizes matched. A VM was heavily active, so this is a noisy screen, not evidence
of a performance gain. Exact native images and execution were not separately
qualified. The shared host lock covered build, tests and capture. Raw samples
and overlay are `/tmp/wago-local-hint-seam-148.jsonl` and
`/tmp/wago-local-hint-seam.json`; the candidate label describes a parent and
an overlay rather than an exact committed tree.

The local-hint extraction was subsequently checked for exact native-code hash
and size parity against the immediately preceding source on all 148 verified
artifacts; no differences were found. Both probes used the same public compile
caller, Go toolchain, one worker and `GOMAXPROCS=1`. The shared host lock covered
the probe builds and image comparison. This check does not measure runtime
execution or establish performance parity.

### Local-hint extraction execution check and removal

The earlier first-call comparison for the local-hint extraction is invalid:
the candidate adapter was built using a different Wago checkout after its
module replacement changed. Its 1.8% and 1.9% ratios cannot be attributed
to the extraction. The extraction was removed; native image and correctness
checks above remain valid because those probes linked the intended worktree.


### Indexed optimization binding setup (discarded)

A temporary overlay constructed a transient name-to-index map while binding
backend optimization options, replacing repeated linear catalog searches during
package initialization. It preserved the binding checks in the prototype.
Fifteen paired fresh-process samples for the 148 hash-verified artifacts gave
candidate/control geometric ratios of 0.9978 compile and 1.0036 peak RSS; native
sizes matched. The host was on AC with a VM, Docker and other activity. The
screen did not justify the extra map allocation; exact native bytes, execution,
correctness and TinyGo were not separately qualified. The overlay was discarded.
The shared host lock covered the build and capture. Raw samples and overlay are
`/tmp/wago-catalog-index-148.jsonl` and `/tmp/wago-catalog-index.json`; the
candidate label identifies the parent plus an overlay.

### 75-workload coverage layout prototype

A temporary overlay moved 585 ARM64 backend and 209 Wasm validator functions
reached by at least 75 of the 148 instrumented workloads into earlier-sorting
per-file companions. Two selected ARM64 functions could not be relocated; the
overlay leaves them in place. The coverage records were collected before the
recent local-hint extraction and its subsequent removal. The overlay does not
move `init` functions and is not yet a production source change.

Two 15-pair fresh-process corpus screens against the prior compiler measured
candidate/control geometric compile ratios 0.9807 and 0.9823, and peak-RSS
ratios 0.9962 and 0.9963. Native sizes matched. VM, Docker and other activity
limit precision. All 148 native code hashes and sizes matched, and Wasm,
ARM64 backend and public runtime suites passed under the overlay. Thirty
fresh-process first-call pairs per workload using an adapter explicitly
verified to link this Wago worktree gave geometric and arithmetic ratios
0.9978 and 0.9982 versus the preceding branch; all oracles passed. These are
screens, not full parity qualification, and do not prove the execution or
RSS goals. The adapter was built from a temporary copy with explicit module
replacements after discovering the original harness had switched checkouts.

The shared host lock covered builds, tests and captures. Overlay, measurements
and first-call summary are `/tmp/wago-common-75.json`,
`/tmp/wago-common-75{,-repeat}-148.jsonl`, and
`/tmp/wago-common-75-first-verified-summary.json`; candidate labels identify
the parent plus an overlay, not an exact committed tree. Preserving build
constraints and testing all affected build configurations remain necessary
before adopting a source layout.

### Source version of 75-workload layout

The prototype was materialized in per-original-file companions, preserving the
original build constraints and leaving initialization declarations in place.
This moves 794 functions; it does not intentionally change compiler decisions.
The source build passed the Wasm, ARM64 backend, public runtime and ARM64
`wago_regalloccheck` suites, Linux ARM64 and AMD64 builds, and a TinyGo 0.41.1
with Go 1.25.8 tiny-add compile smoke test. All 148 native code hashes and
lengths matched the preceding compiler. This TinyGo smoke is not a full suite.

On the 148 hash-verified artifacts, 15 fresh-process compile pairs per workload
against main `266b67c7b947b363c04802c3500a10646dd22984` gave geometric ratios
0.8900 for compile and 0.9377 for peak RSS; mean workload-median RSS was 6.50
versus 6.93 MiB. Thirty fresh-process first-call pairs gave geometric and
arithmetic ratios 1.0036 and 1.0039. All oracles passed. A five-launch,
nine-sample steady screen gave geometric and arithmetic ratios 1.0014 and
1.0022. Five slowest first-call cases were repeated with 100 pairs each; all
bootstrap intervals included parity. These exploratory checks do not establish
parity for every workload and do not correct for multiple comparisons. VM and
other host activity limit precision. Source versus overlay compile and RSS
ratios were 0.9988 and 0.9931. The shared host lock covered builds, tests and
captures; the first-call adapter's Wago module replacement was checked.

Raw captures and summaries are `/tmp/wago-common-75-source-main-148.jsonl`,
`/tmp/wago-common-75-source-main-summary.json`,
`/tmp/wago-common-75-source-first-main/`,
`/tmp/wago-common-75-source-first-outliers/`, and
`/tmp/wago-common-75-source-steady-main/`. The source was uncommitted when
measured; the capture label identifies its parent, not an exact source tree.

The committed source layout also passed `go test ./...` with Go 1.25.8 on
Darwin ARM64, including `cli/manager/internal/standalone` and its TinyGo
builds. The shared host lock covered the full test batch. The complete log is
`/tmp/wago-common-75-full-tests.log`. This verifies the suite under that
specific toolchain, not every build configuration.

### Bounded native loop constant inventory

The ARM64 native loop-constant matcher now inventories decoded multiword
constants once for each already-bounded loop, then compares the inventory in
source order using the existing savings and tie rules. Its fixed 64-entry array
is sufficient because the admitted loop is at most 128 native words and each
inventoried constant occupies at least two. The earlier candidate screen also
checks for a matching second MOVK before decoding a multiword materialization.
A long-loop regression exercises the inventory with many unrelated constants.

Two 15-pair fresh-process screens against the preceding source measured
candidate/control geometric compile ratios 0.9880 and 0.9925, with peak RSS
ratios 1.0001 and 1.0002. The 148 hash-verified artifacts produced identical
native image hashes and lengths under the overlay. ARM64 backend, public
runtime and register-check tests passed. Against exact main, the source build
measured geometric compile and peak-RSS ratios 0.8861 and 0.9399 in 15 pairs;
mean workload-median peak RSS was 6.52 versus 6.93 MiB. Thirty first-call pairs
per workload averaged 0.9971 geometric and 0.9972 arithmetic; all result
oracles passed. The execution adapter was verified to link this worktree.
These measurements do not establish parity for all individual workloads or
steady execution. VM and other host activity limit precision.

The shared host lock covered builds, tests and captures. Raw samples are
`/tmp/wago-native-const-inventory{,-repeat}-148.jsonl`,
`/tmp/wago-native-const-source-main-148.jsonl`, and
`/tmp/wago-native-const-source-first-main/`. The source was uncommitted when
captured, so its recorded label identifies its parent rather than an exact
committed tree.

### Deferred loop-constant match allocation (discarded)

An overlay counted matches for each native loop-constant candidate and built
only the winning use list, avoiding temporary lists for losing candidates.
Fifteen paired fresh processes per workload over 148 verified artifacts gave
candidate/control geometric ratios 0.9996 compile and 1.0005 peak RSS; native
sizes matched. A VM and other host work were active. Exact native bytes,
correctness and execution were not qualified, and the overlay was discarded
because the screen did not demonstrate a benefit. The shared host lock covered
build and capture. Raw samples and overlay are
`/tmp/wago-native-const-defer-uses-148.jsonl` and
`/tmp/wago-native-const-defer-uses.json`; the candidate is an overlay, not a
committed tree.

### Function-scoped validation-to-hint prototype

A temporary prototype streamed provisional, decoded validation events to the
existing ARM64 hint logic one function at a time. It matched the prototype's
restricted hint fields, call summaries, validation facts and source offsets on
all 148 hash-verified artifacts; a late-invalid-body test received the abort
signal. In that cohort it reused decoded indexes or integer constants for
208,967 of 356,065 events. It did not yet implement interval and last-get
sidecars or all Wasm effects, and it still reread memory and structured
immediates. It is not a production compiler integration.

A fresh-process phase-only screen compared validation plus that restricted hint
work. The current compact event and numeric-run prototype measured 1.0906
times the baseline geometrically and 1.0917 arithmetically in 15 alternating
pairs per artifact. Earlier screens allocated unused reference arrays in the
streamed mode, so their ratios do not isolate the handoff cost and should not
be used as a fair comparison. Even the balanced screen is not public compile
latency or RSS; incomplete hint work, prototype setup, callbacks and host
activity limit interpretation. This implementation is not yet a viable
performance replacement. Existing production paths remain unchanged.

A reproducible patch, overlay builder, test and phase probe are in
`scripts/compilemem/experiments/validation-hint-stream/`. The shared host lock
covered builds, tests and captures. The experiment README records the missing
semantics, commands and raw sample locations.

A separate overlay deferred loading control merge/root state until nontrivial
block exits. Two 15-pair screens measured candidate/control compile ratios
0.9923 and 0.9918 and peak-RSS ratios 0.9974 and 0.9979; the ARM64 backend,
Wasm and public runtime suites and 148 native image hashes passed under the
overlay. It was not retained while focus shifted to pipeline integration; it
was not qualified for execution or all feature profiles. Raw captures are
`/tmp/wago-end-frame-lazy{,-repeat}-148.jsonl`.

### Loop lookahead census

A temporary, instrumented ARM64 public-compile probe counted invocations and
source bytes visited by `scanLoopSetLocals` on the 148 hash-verified artifacts,
with one worker and `GOMAXPROCS=1`. The scan ran in 37 workloads: 1,524 calls
visited 471,096 source bytes in total. Of these, 395 calls and 61,697 bytes
had no scoped-constant collector. yyjson accounted for 228,975 scanned bytes,
PCRE2 44,053, and nanosvg 35,199. Bytes are visits, not distinct bytes, and
include nested loops revisited by enclosing scans. This is an instrumented
census, not timing or a measurement of savings.

The existing Linux ARM64 warm profile attributed 2.03% of its samples
cumulatively to this scanner. That is a different environment and workload
mix, but together the results make a local-set-only cache a weak route to the
full-cohort target. A useful integration must also carry scoped-constant and
call-preservation facts, preserve conservative handling of incomplete scans,
and be measured for sidecar cost. The shared host lock covered the build and
census. Raw output and temporary overlay are `/tmp/wago-loopscan-census-148.json`
and `/tmp/wago-loopscan-census-overlay.json`.

A shared loop summary cannot simply store the current `scopedLoopConstUses`
mask while the module hint scanner is still walking the function: that mask is
indexed by the function's final four selected constants, which are chosen only
at the end of the scan. It also cannot decide the existing call-preservation
proof solely from a Wasm call effect: `call_indirect` admission depends on
backend policy, prepared table targets, callee hints, EH depth and the current
FP pin mask. These are distinct from Wasm effects.

A viable bounded experiment would collect normalized constant/consumer pairs,
local writes, blocking native-lowering operations and call descriptors for
active loops during the existing hint walk; after selecting function constants,
map those candidates to the four selected slots. At loop entry, resolve call
preservation using the actual backend state. Any candidate, nesting or call
inventory overflow must retain the original scan, including its 512-byte and
4,096-unit wide-probe budgets. Nested loops must contribute to every enclosing
loop that the current scanner would visit, and inline bodies need independent
source identity and local-base handling. This is a proposed experiment, not an
implemented or measured optimization; the extra nested bookkeeping and
sidecars may cost more than the scan they replace.

### Profile-guided host-code layout screens

Two temporary overlays moved existing ARM64 backend and Wasm validator
functions selected by the earlier Linux ARM64 warm-compilation CPU profile to
earlier-sorting companion files. The larger overlay moved 105 ARM64 and 19
validator declarations; the smaller moved 27 and six. Selection used profile
symbol names and could include same-named declarations, so these are host-code
layout probes rather than exact profile-order layouts. The overlays did not
preserve every source build constraint and are not candidates for production.

Fifteen paired fresh-process Darwin ARM64 public-compile samples per artifact,
Go 1.27.1 and one worker, gave geometric candidate/control ratios of 1.0024
compile and 0.9975 peak RSS for the larger layout, and 1.0092 and 0.9974 for
the smaller. All 148 native byte counts matched. The warm Linux profile is not
a Darwin cold profile, host activity and Go's code layout limit interpretation,
and exact native hashes, execution and other build configurations were not
qualified. Neither screen supports retaining these changes. The shared host
lock covered generation, builds and measurements. Raw overlays and captures are
`/tmp/wago-profile-layout{.json,-148.jsonl}` and
`/tmp/wago-profile-30{.json,-148.jsonl}`.

A further temporary layout placed 97 ARM64 backend and ten validator
functions into individual earlier-sorting files ordered by the same warm Linux
profile's symbol rank. The generator retained source build tags in these
companions, but name-based matching can include same-named declarations and
this overlay was not qualified across all build profiles. Fifteen paired
fresh-process Darwin ARM64 samples per artifact measured candidate/control
geometric ratios of 1.0090 compile and 1.0031 peak RSS; native sizes matched.
The sample did not check exact images or execution. Host activity and the
cross-platform, warm profile limit interpretation; the result does not
support retaining this layout. The shared lock covered generation, build and
capture. Overlay, generator and samples are `/tmp/wago-ranked-layout.json`,
`/tmp/wago-ranked-layout-gen.go`, and `/tmp/wago-ranked-layout-148.jsonl`.
The remote main reference was rechecked and remained
`266b67c7b947b363c04802c3500a10646dd22984`.

### Identical-caller exact-main refresh

The previous `29778b1f2` versus main compile screen used two slightly different
caller source files: both used the public `Compile` API, but the branch caller
also checked argument count and stdout errors. This difference can change host
code layout. The reported 11.4% and 6.0% figures should therefore be read as
mixed-caller results, not as an identical-caller comparison.

A new comparison built both revisions from exactly `/tmp/wago-darwin-lean-probe.go`
(SHA-256 `4b7183204ff12e86decb97aea8ca3d2b432bb72a9ec57e222ce9dca0b7298c4c`),
with Go 1.27.1, `GOWORK=off`, one function worker and `GOMAXPROCS=1`. The
baseline source copy was checked against main
`266b67c7b947b363c04802c3500a10646dd22984`: all 5,569 tracked Go and module
files matched their Git blob hashes, with no extra Go files. The branch build
was from `e65d09195cb27468b5bd77f67d705934973517b9`; its non-code changes to
`.gitignore` and deleted documentation were not staged or modified. Both
binaries report `command-line-arguments` as their main package. Their SHA-256
hashes are `43bca15241bb5701d0be312a55fc5802614a228c9458ab9c65a3c8d2cc9dacce`
(main) and `03e3b8ae3cac8452648c2860db94cd2c1bcc0a782aa823c463242fa8027751c7`
(branch).

Thirty paired fresh processes for each of the 148 hash-verified artifacts gave
candidate/main geometric and arithmetic ratios of 0.8891 and 0.8900 for
compile time, and 0.9402 and 0.9403 for peak RSS. The arithmetic means of
workload-median peak RSS were 6.93 MiB for main and 6.52 MiB for the branch.
Native byte counts matched; this capture did not compare image hashes,
metadata, first call or steady execution. The shared host lock covered builds
and capture. The host was on AC, but a VM and Docker were active, so these are
not isolated timing results. The cohort overlaps 144 of the historical
173-workload Slipstream report; the report lacks artifact hashes and the 29
remaining contracts were not available in this local manifest. Do not treat
this screen as a result for those missing contracts. Raw samples and summary:
`/tmp/wago-identical-caller-main-148.jsonl` and
`/tmp/wago-identical-caller-main-summary.json`.

### Reconstructed historical workload IDs

The 29 IDs absent from the 148-contract local capture were reconstructed as
27 original Wago corpus artifacts and contracts from the historical report's
named Wago revision, plus two synthetic modules from the local wasmbench
corpus generator. Their artifacts are hash-checked against the source catalog
or generated bytes, and their execution oracles passed. Combined with the 144
shared IDs, this covers all 173 reported IDs. It is not the historical sealed
bundle: the report does not provide artifact hashes, and the 144 existing
wasm.fyi artifacts are locally rebuilt versions. Do not treat ID coverage as
proof of artifact or oracle identity with that report.

Using identical callers and 30 fresh compile pairs per ID, the reconstructed
cohort's candidate/main geometric ratios were 0.8950 compile and 0.9422 peak
RSS; mean workload-median RSS was 6.96 MiB versus 6.56 MiB. All 173 native
image hashes matched. Separate first-call and steady screens passed all exact
oracles, with geometric ratios 1.0007 and 1.0047, respectively. Follow-up
outlier repeats, limitations and artifact/contract fingerprints are in
`scripts/compilemem/experiments/reconstructed-173/`. VM and Docker activity
limit timing precision. The compile and RSS goals remain unmet.

### Grouped pointer-bearing function state (discarded)

The ARM64 per-function state has 214 fields, 37 of which contain Go pointers.
A reflect-based census found that the last pointer-bearing field ended around
2.6 KiB into the 2,720-byte state. An experimental field reorder grouped all
pointer-bearing fields into its first 768 bytes, leaving the overall size
unchanged. This reduces the pointer-bearing span traversed by the Go write
barrier when `compileFuncAttempt` resets the state, without bypassing the
barrier. Targeted ARM64 state/reset tests passed.

In 15 alternating fresh-process pairs on all 173 reconstructed workload IDs,
with the identical public compile caller and Go 1.27.1 on Darwin ARM64, the
candidate/control geometric ratios were 1.0019 for compilation and 0.9979 for
peak RSS. Native sizes matched; image hashes and execution were not checked.
These small differences do not establish a useful improvement, so the field
reorder was discarded. The shared host lock covered the build, test and capture;
the capture and summary are `/tmp/wago-fn-reordered-173.jsonl` and
`/tmp/wago-fn-reordered-173-summary.json`. This reconstructed set has verified
local artifact hashes but cannot establish the original report's artifact
identity. The host was not isolated from unrelated processes.

### Reference-only decoder descriptor reset (discarded)

A prototype retained the existing shared 64 KiB descriptor budget but reset
only slice references in pooled function and data descriptors, leaving scalar
fields to be overwritten by the next decode. The purpose was to reduce the
pointer-aware bulk clearing visible in a repeated Linux compile profile; that
profile does not by itself establish cold-process cost. Wasm compiler and
public runtime tests passed. The prototype was not qualified for all feature
profiles, reference lifetime scenarios, native image equality or execution.

Fifteen alternating fresh-process pairs on 173 reconstructed workload IDs,
using the identical public compile caller and Go 1.27.1 on Darwin ARM64, gave
candidate/control geometric ratios of 1.0048 for compile time and 1.0007 for
peak RSS. Native sizes matched. The reconstructed IDs use verified local
artifacts but do not establish historical artifact identity. The host was not
isolated from unrelated activity. The reference-only reset did not show a
useful improvement and was discarded. The shared host lock covered the build,
tests and capture; raw samples and summary are
`/tmp/wago-descriptor-pointer-173.jsonl` and
`/tmp/wago-descriptor-pointer-173-summary.json`.

### Shared binary operand-shape gate (discarded)

An ARM64 prototype checked once whether either operand of a deferred binary
node was itself deferred, skipping several existing tree recognizers when
both operands were concrete. Their ordering and the normal fallback lowering
were retained. ARM64 backend and public runtime suites passed. In 15 and 30
alternating fresh-process pairs over the 173 reconstructed workload IDs,
using the identical public compile caller and Go 1.27.1 on Darwin ARM64,
candidate/control geometric ratios were 0.9977 and 0.9964 for compile time,
and 0.9983 and 0.9980 for peak RSS, respectively. Native image sizes matched;
exact image bytes, execution and non-default build profiles were not separately
qualified. The reconstructed IDs have verified local artifacts but do not
establish historical artifact identity. Unrelated activity on the host limits
precision. The small observed differences did not justify another hot-path
condition, so the prototype was discarded. The shared host lock covered build,
tests and both captures. Samples and summaries are
`/tmp/wago-binary-shape{,-repeat}-173.jsonl` and
`/tmp/wago-binary-shape{,-repeat}-173-summary.json`.

### Resolved ARM64 lowering option table (discarded)

A generated prototype replaced 269 `f.opt` sites with indexed boolean reads
from a per-worker table of 114 options. It rebuilt the table whenever the
immutable selection changed and retained a policy lookup fallback for direct
`fn` construction in tests. ARM64 backend and public runtime suites passed.
The prototype was not qualified for all feature profiles, concurrency,
TinyGo, native image bytes, or execution.

In 15 alternating fresh-process pairs per workload across 173 reconstructed
local IDs, using the same public compile caller and Go 1.27.1 on Darwin ARM64,
candidate/control geometric ratios were 0.9994 for compile time and 0.9988
for peak RSS. Native image sizes matched. The host was not isolated from
unrelated activity; the reconstructed local artifact hashes do not establish
historical artifact identity. These differences do not justify the added
state and generated dispatch, so the prototype was discarded. The shared host
lock covered build, tests and capture. Generator, raw samples and summary are
`/tmp/wago-fast-options-generate.py`, `/tmp/wago-fast-options-173.jsonl` and
`/tmp/wago-fast-options-173-summary.json`.

### Specialized call-making body loop (discarded)

An ARM64 prototype selected a separate source-order body loop for call-making
functions when interval control, streaming reduction, store forwarding and
select groups could not activate. The ordinary loop remained the fallback.
ARM64 backend and public runtime suites passed. Native image sizes matched,
but exact image bytes, execution, malformed-input coverage and other feature
profiles were not separately qualified.

Fifteen and 30 paired fresh-process samples on 173 reconstructed local IDs,
with the identical public compile caller and Go 1.27.1 on Darwin ARM64,
measured candidate/control geometric ratios of 0.9955 and 0.9978 for compile,
and 0.9945 and 0.9948 for peak RSS. A subsequent 15-pair same-binary on/off
comparison measured 1.0001 for both compile and RSS. The comparisons are
noisy and do not isolate the earlier layout difference, but they do not show
that the duplicate loop itself helps. It was discarded. The host was not
isolated from unrelated activity, and verified local artifact hashes do not
establish historical artifact identity. The shared host lock covered builds,
tests and captures. The generator and raw samples are
`/tmp/wago-fast-body-generate.py`, `/tmp/wago-fast-body-173.jsonl`,
`/tmp/wago-fast-body-repeat-173.jsonl`, and
`/tmp/wago-fast-body-switch-173.jsonl`.

### Batched operand-block unlink (discarded)

An ARM64 prototype detached the contiguous operand subtrees of a completed
valent block with one schedule-list unlink, then walked them to clear plugin
sidecars, update deferred counts and recycle IDs. It retained the debug
register-consumption checks. ARM64 backend, public runtime and
`wago_regalloccheck` backend suites passed. In 15 alternating fresh-process
pairs per workload across 173 reconstructed local IDs, with the identical
public compile caller and Go 1.27.1 on Darwin ARM64, candidate/control
geometric ratios were 1.0016 for compile and 1.0005 for peak RSS. Native
image sizes matched; exact bytes, execution, custom plugin cases and other
build profiles were not separately qualified. The host was not isolated from
unrelated activity. Verified local artifact hashes do not establish historical
artifact identity. The flat result did not justify changing operand-list
invariants, so the prototype was discarded. The shared host lock covered build,
tests and capture. Samples and summary are `/tmp/wago-bulk-retire-173.jsonl`
and `/tmp/wago-bulk-retire-173-summary.json`.

### Split scalar opcode dispatcher (discarded)

An ARM64 prototype split local, integer-constant and scalar integer opcodes
from the existing dispatcher while retaining their source-order lowering. The
same-binary on/off variant passed ARM64 backend and public runtime suites. In
15 alternating fresh-process pairs across 173 reconstructed local IDs, Go
1.27.1 on Darwin ARM64, it measured enabled/disabled geometric ratios of 0.9989
for compilation and 0.9998 for peak RSS. A separate source variant removed the
duplicate cases from the old dispatcher and measured 1.0067 and 1.0005 against
the preceding source. Native image sizes matched in both; exact bytes,
execution and non-default configurations were not separately qualified. The
host was not isolated from unrelated activity, and local artifact hashes do
not establish historical artifact identity. Neither variant showed a useful
benefit, so both were discarded. The shared host lock covered builds, tests and
captures. Generators and samples are `/tmp/wago-scalar-dispatch-gen.py`,
`/tmp/wago-scalar-dispatch-source-gen.py`, `/tmp/wago-scalar-dispatch-173.jsonl`
and `/tmp/wago-scalar-dispatch-source-173.jsonl`.

### Direct private JIT output (discarded)

A Darwin ARM64 prototype changed the serial compiler's private output from
deferred staging to a writable `MAP_JIT` code buffer, retaining that mapping
for later activation. This uses the existing code-buffer ownership path and
does not intentionally change source or native lowering. The prototype did
not implement a fallback for a failed or disallowed JIT mapping; hardened
runtime mapping limits, concurrent compiles, failure cleanup, image bytes,
instantiation and execution were not qualified.

In 15 alternating fresh-process pairs for 173 reconstructed local IDs with the
same binary and Go 1.27.1, `GOMAXPROCS=1`, enabling direct output measured
1.0146 times compile time and 1.0100 times peak RSS geometrically. Native image
sizes matched. The host was not isolated from unrelated activity, and local
artifact hashes do not establish historical artifact identity. Direct output
could move activation work but this screen did not measure it; the compile and
RSS results do not support adoption. The shared host lock covered the build
and capture. Patch, samples and summary are `/tmp/wago-direct-jit-prototype.patch`,
`/tmp/wago-direct-jit-173.jsonl`, and `/tmp/wago-direct-jit-173-summary.json`.

### Host-code file-order screens (discarded)

Four temporary Darwin ARM64 overlays reordered 88 existing hot backend files
containing no package-level `var` declaration or `init` function. They did not
intentionally alter lowering. Seven alternating fresh-process pairs over 173
reconstructed local workload IDs, with the identical public compile caller and
Go 1.27.1, measured candidate/control geometric compile ratios 0.9880, 1.0000,
0.9937 and 0.9993, and peak-RSS ratios 0.9947, 0.9900, 0.9952 and 0.9978.
Native sizes matched. Thirty-pair repeats of the first two gave compile ratios
1.0032 and 1.0053, and RSS ratios 0.9950 and 0.9909. The compilation movement
was not consistently beneficial, and the small RSS change does not justify
reordering 88 files. Exact native bytes, execution, build tags and complete
initialization behavior were not separately qualified, so no layout was
retained. The host was not isolated from unrelated work; local artifact hashes
do not establish historical artifact identity. The shared host lock covered
build and separate captures. Generator, overlays, and samples are
`/tmp/wago-order-screen-gen.py`, `/tmp/wago-order-screen-{0,1,2,3}.json`,
`/tmp/wago-order-screen-{0,1,2,3}-173.jsonl`, and
`/tmp/wago-order-screen-{0,1}-repeat-173.jsonl`.

### Conservative source effects and scalar ranges

The shared effect model now distinguishes table reads and writes, and includes
both in unknown effects. General memory-disjointness queries reject accesses
with missing memory classification or effects outside scalar memory and traps.
The ARM64 forwarding path constructs both scalar descriptors itself and uses
the separate range-only proof, keeping trap ordering independent from address
disjointness.

Shared compiler, ARM64 backend, public runtime and `wago_regalloccheck` tests
passed, as did a Linux ARM64 Go build and TinyGo 0.41.1 with Go 1.25.8 build
and tiny-add compilation. The 173 reconstructed local workloads produced 346
matching native images and selected metadata under default and explicit bounds
modes. Fifteen- and 30-pair Darwin ARM64 fresh-process screens using Go 1.27.1
measured candidate/control geometric compile ratios 1.0002 and 0.9998, and
peak-RSS ratios 0.9975 and 0.9976. The small differences are sensitive to host
activity and do not establish a performance gain. Execution was not separately
measured; matching images and selected metadata do not cover every runtime
property. The shared host lock covered builds, tests and captures. Samples,
summary and parity receipts are `/tmp/wago-effects-specialized{,-repeat}-173.jsonl`,
`/tmp/wago-effects-specialized{,-repeat}-173-summary.json`, and
`/tmp/wago-effects-image-specialized-parity-173.json`.

### Expanded source effect descriptors

The shared source-effect classifier now identifies numeric conversions and
control, memory size/grow, the core bulk-memory/table prefix and the core
atomic prefix. It separately tracks segment reads and writes, including them
in unknown effects. Unknown prefixes and subopcodes stay conservative. These
descriptors do not encode native clobbers or prove address disjointness, and
they are not yet a validator-to-backend instruction stream.

Shared compiler, ARM64 backend and public runtime tests passed. Linux ARM64 Go
and TinyGo 0.41.1 with Go 1.25.8 builds succeeded, with a TinyGo tiny-add
compile smoke. In 15 paired Darwin ARM64 fresh-process samples per each of 173
reconstructed local IDs, Go 1.27.1 with one worker, candidate/control geometric
ratios were 0.9981 compile and 1.0002 peak RSS. Native hashes and selected
metadata matched in both default and explicit bounds modes for all workloads.
These small differences do not establish a gain; execution and all feature
profiles were not separately qualified. The shared host lock covered builds,
tests and captures. Raw data and parity receipts are
`/tmp/wago-expanded-effects-173.jsonl`,
`/tmp/wago-expanded-effects-173-summary.json` and
`/tmp/wago-expanded-effects-parity-173.json`.

### Guard-mode pending-trap proof (discarded)

An ARM64 prototype recorded absence of integer div/rem in the existing
bytecode hint scan. It could skip a pending-trap walk in explicit-bounds mode,
or in signal mode when neither the function nor any inlined callee touched
memory. Custom instructions and missing proofs fell back. The existing
crowded-product finalization still ran when applicable. ARM64 backend, public
runtime and register-check suites passed; a focused test covered opcode-like
immediate bytes. Exact native hashes, trap-effect order, all inlining and
feature profiles, and execution were not separately qualified.

Fifteen alternating fresh-process pairs on 173 reconstructed local IDs, Go
1.27.1 on Darwin ARM64 with the identical public caller, measured a 1.0107
compile geometric ratio and 0.9988 peak-RSS ratio against the preceding source;
native sizes matched. Host activity limits precision, and local artifact hashes
do not establish historical identity. The proof did not demonstrate a gain and
was discarded. The shared host lock covered builds, tests and capture. Patch,
raw samples and summary are `/tmp/wago-guard-no-trap-prototype.patch`,
`/tmp/wago-guard-no-trap-173.jsonl`, and
`/tmp/wago-guard-no-trap-173-summary.json`.

### Shared table-effect hint handoff (discarded)

A prototype derived core bulk-prefix table-mutation hints from the shared
source-effect descriptor after the existing immediate classifier decoded each
instruction. Other cases retained the existing kind-based classifier. A
focused equivalence test plus shared compiler, ARM64 backend and public
runtime suites passed. In 15- and 30-pair fresh-process Darwin ARM64 screens
on 173 reconstructed local IDs, candidate/control geometric compile ratios
were 0.9986 and 1.0083; RSS ratios were 1.0029 and 1.0027. Native sizes
matched, but exact image bytes, execution, other feature profiles and all
malformed encodings were not separately qualified. Host activity limits
precision; local artifact hashes do not establish historical artifact identity.
Because the scanner already has the decoded instruction kind, the added
classification did not show a benefit and was discarded. The shared host lock
covered builds, tests and captures. Patch and samples are
`/tmp/wago-effects-table-handoff.patch`,
`/tmp/wago-effects-table-handoff-173.jsonl`, and
`/tmp/wago-effects-table-handoff-repeat-173.jsonl`.

### Float-map producer hint handoff (discarded)

A temporary ARM64 overlay added a function-level float-load bit to the existing
hint scan. Together with the existing float-constant hint and local types, it
let the float-map loop recognizer skip its prefix scan when no floating producer
could exist in the current function. Inlined bodies retained the original path;
the AST hint path also recorded float loads. The producer check was a rejection
proof, not a change to the vectorization recipe. This prototype was not fully
qualified for malformed inputs, exact native bytes, metadata or execution.

Fifteen alternating fresh-process pairs per reconstructed workload, standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave candidate/control
geometric ratios of 1.0047 for compile time and 1.0004 for peak RSS. All 173
native byte counts matched. The host was not isolated, and these small changes
are noisy. The overlay did not demonstrate a benefit and was not retained. It
was compared against branch production binary `4f682a2b5`, not main; the local
workloads and hashes do not prove identity to the historical Slipstream report.
The shared host lock covered build and capture. Generator, overlay, raw samples
and summary are `/tmp/wago-float-map-handoff.py`,
`/tmp/wago-float-map-handoff.json`, `/tmp/wago-float-map-handoff-173.jsonl`
and `/tmp/wago-float-map-handoff-173-summary.json`.

### Native-finalizer predicate order (discarded)

A temporary ARM64 overlay moved several cheap native-word mask checks before
per-function eligibility and bounded-site checks in the existing finalizer
scan. The predicates and rewrite order were otherwise unchanged. Fifteen
alternating fresh-process pairs per reconstructed workload on Go 1.27.1 Darwin
ARM64, one worker and `GOMAXPROCS=1`, measured candidate/control geometric
ratios of 1.0059 compile and 0.9979 peak RSS; native byte counts matched. The
host was not isolated and these small differences are noisy. Exact native
bytes, execution and feature variants were not qualified; the source change was
not retained. The shared lock covered build and measurement. Generator, overlay,
capture and summary are `/tmp/wago-word-first-gen.py`,
`/tmp/wago-word-first-overlay.json`, `/tmp/wago-word-first-173.jsonl` and
`/tmp/wago-word-first-173-summary.json`. The local reconstructed artifacts are
hash-verified but cannot be proven identical to the historical report.

### SIMD source-effect classification

The shared source-effect descriptor now classifies decoded SIMD subopcodes via
the Wasm decoder's own opcode tables. Valid pure SIMD instructions have no
Wasm memory effect; vector and lane loads retain memory-read and trap effects,
and stores retain memory-write and trap effects. Reserved subopcodes and
SIMD or relaxed-SIMD families disabled by the build remain conservative.
An access still needs its decoded memory index, range and independent trap
proof before any motion. Native clobbers and safepoints are separate. This
extends the descriptor; it does not yet attach per-instruction effects to a
production scheduler or replace a compiler pass.

The default Wasm validator, shared compiler, ARM64 backend and public runtime
suites passed. The classification tests passed with `wago_no_simd` and with
`wago_no_relaxed_simd`; TinyGo 0.41.1 using Go 1.25.8 built the public probe
and compiled tiny-add. A full `wago_no_simd` suite run failed tests that assume
SIMD is enabled. The representative `TestBytecodeSummaryImmediateMatrix`
failure was reproduced on exact main `266b67c7b947b363c04802c3500a10646dd22984`.

All 173 reconstructed workload native images and selected published metadata
matched the preceding branch for both default and explicit bounds modes (346
comparisons). In 15 alternating fresh-process pairs per workload, standard Go
1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, candidate/control geometric
ratios were 0.9989 compile and 1.0001 peak RSS. The small movements are noisy
and do not establish a performance gain. The local artifact hashes are verified
but do not establish identity to the historical Slipstream report; the host was
not isolated. The shared lock covered builds, tests and captures. Raw output,
summary and image comparison are `/tmp/wago-simd-effects-173.jsonl`,
`/tmp/wago-simd-effects-173-summary.json` and
`/tmp/wago-simd-image-parity-173.json`.

### GC flag initializer locality (discarded)

A temporary Darwin ARM64 overlay converted the `nativeStructAllocEnabled` and
`gcProductRequiredGateEnabled` environment-flag initializers into equivalent
package variable initializers. The resulting lean executable no longer had the
two separate Wago `init.0` and `init.1` symbols; its combined package
initializer grew by 112 bytes. That symbol movement alone does not establish
physical page savings or prove initialization-order behavior in every build.

In 15 alternating fresh-process pairs per reconstructed workload, standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, candidate/current
geometric ratios were 1.0155 for compile and 1.0001 for peak RSS. Native byte
counts matched. The host was not isolated, and exact native images, nondefault
environments, other build profiles and execution were not qualified. This
overlay did not advance the goal and was discarded. The local artifact hashes
are verified but do not establish historical Slipstream artifact identity.
Build and capture used the shared host lock. Generator, overlay, samples and
summary are `/tmp/wago-init-gc-locality-gen.py`,
`/tmp/wago-init-gc-locality.json`, `/tmp/wago-init-gc-locality-173.jsonl` and
`/tmp/wago-init-gc-locality-173-summary.json`.

### TinyGo exact-main comparison and Linux RSS control

A Linux ARM64 comparison using the same TinyGo 0.41.1 / Go 1.25.8 caller,
one worker, `GOMAXPROCS=1`, and 15 fresh-process pairs per reconstructed ID
measured candidate/main compile ratios of 0.9104 geometric and 0.9122
arithmetic. Mean workload-median RSS was 1.994 MiB on the branch versus
1.971 MiB on exact main (geometric ratio 1.0116). The RSS uses the maximum of
self-reported high-water marks before and after closing the compiled image and
a small launcher's `wait4` value; the counters sometimes disagree, and the
final status read does not observe later process exit. All native sizes matched;
exact images, full result oracles and execution were not qualified. TinyGo
LLVM emitted reserved-register clobber warnings in both builds. This is a
separate Linux TinyGo comparison, not the standard-Go goal measurement.

A controlled launcher test demonstrated that an RSS-heavy pre-exec parent can
inflate Linux `wait4` peak RSS from about 1.9 MiB to about 64 MiB while the
child's post-exec `VmHWM` remains about 1.9 MiB. In an invalid Python-direct
capture all 5,190 `wait4` values were the same 28.36 MiB. This failure mode is
consistent with, but does not prove the cause of, the historical report's
constant 25.60 MiB Wago figure. The sealed historical bundle and collector
trace were unavailable. See `scripts/compilemem/experiments/linux-tinygo-rss`
for the reproducible tooling, limitations, selected workload repeats and data
paths. The host was not isolated; the local hashes do not prove historical
artifact identity. Shared host locking covered builds and measurement.

### Standard Go Linux ARM64 exact-main comparison

Using the small Linux RSS launcher described in
`scripts/compilemem/experiments/linux-tinygo-rss`, two batches of 15 paired
fresh-process public compiles per reconstructed workload compared exact main
`266b67c7b947b363c04802c3500a10646dd22984` with branch production source
`c5aa49b0f`. Both used standard Go 1.25.8, Linux ARM64 in Docker,
`GOMAXPROCS=1`, one worker and identical caller source. The second batch
reversed launch order. Candidate/main compile geometric ratios were 0.8405
and 0.8526; RSS geometric ratios were 0.9346 and 0.9337. Mean workload-median
RSS was 6.43 versus 6.01 MiB in the first batch and 6.65 versus 6.21 MiB in
the repeat. These still miss the requested 30% compile and 31% RSS reductions.

Native byte counts matched in both batches. Separate Linux ARM64 Go 1.25.8
probes matched exact native images and selected published metadata for all 173
workloads under both default and explicit bounds (346 comparisons). This does
not establish full Linux execution or result-oracle parity. The local artifact
hashes are verified but do not establish identity to the historical report;
the host was not isolated, and absolute measurements shifted between batches.
The host lock covered builds and captures. Method, outliers and raw paths are
in the experiment README.

### Sharing proven-zero ARM64 local scores

The reconstructed 173-ID cohort retains a mean of about 530 bytes per module
for ARM64 function hint headers and local-score and last-get sidecars; its
largest module has 301 functions. A many-function synthetic case exposes a
different worst case: 5,000 functions with 64 unused locals previously retained
1,280,000 bytes of zero scores. The new path shares a zero vector for
individual functions whose raw bodies contain no local instruction byte.
Immediate bytes can conservatively prevent sharing. The proof examines at
most 64 KiB and requires at least 512 functions, 8,192 score slots and 4,096
saved slots; functions with interval-region storage remain dense. If exception
handling is discovered late, the scores are materialized into dense storage.

Two 30-pair Darwin ARM64 standard-Go fresh-process comparisons against the
immediately preceding branch reduced peak RSS by 12.4–12.5% on the all-unused
case and 6.3–6.4% with half the functions reading a local. Compile timings
were noisy, especially on the all-unused case. These are synthetic cases, not
an overall improvement: no 173-ID cohort module selects this path. A 15-pair
cohort screen produced candidate/previous geometric ratios of 0.9986 for
compile time and 0.9960 for RSS, consistent with noise. The host was not
isolated. The generator under `scripts/compilemem/experiments/shared-zero-scores`
reproduces both Wasm input hashes. Raw samples are in
`/tmp/wago-mixed-score-stress{,-repeat}.jsonl` and
`/tmp/wago-mixed-score-173.jsonl`.

Native images and selected metadata matched the previous branch for all 173
IDs and both stress modules under default and explicit bounds (350
comparisons). Serial and parallel hint tests cover mixed functions, calls,
the proof budget and late exception handling; targeted race tests, public
execution and full ARM64 register-allocation-check package tests passed.
Linux ARM64 standard-Go cross-build and Darwin TinyGo smoke compile passed.
These checks do not prove full-corpus execution performance parity.

### Darwin loop-free native finalizer scan

For Darwin ARM64 functions whose finalizer state has no loop, the native-word
scan now omits four candidate checks whose existing eligibility conditions
all require a loop. Other checks retain their original order and the normal
scan remains for loop-bearing functions. A Darwin differential test compares
both scans on 200 generated streams with forward branches and stack
store/load candidates, excluding loop-only rewrite patterns. The two scans
must be kept in sync when modifying shared finalizer checks.

On 173 reconstructed IDs, standard Go 1.27.1 Darwin ARM64, one worker and
`GOMAXPROCS=1`, 15 and 30 alternating fresh-process pairs against the prior
branch gave candidate/control compile geometric ratios of 0.9948 and 0.9876,
and RSS ratios of 0.9979 and 0.9978. A 15-pair same-binary switch screen
measured 0.9938 compile and 1.0000 RSS. These small results are sensitive to
binary layout and background activity; they do not satisfy the overall goal.
An unrestricted version measured 0.9931 and 0.9896 compile on Darwin but
1.0002 compile and 1.0037 RSS on Linux in one batch. A smaller grouped-scan
alternative measured 0.9969 compile and 1.0021 RSS on Darwin and was not
retained. The Darwin-only version had identical Linux `.text` bytes to its
control; a separate Linux Go 1.25.8 screen measured 1.0016 compile and 0.9999
RSS. Native sizes matched in all screens. Machine load and absolute Linux
compile timings varied; these are not isolated measurements.

Final-source native hashes matched the previous branch in default and explicit
bounds modes across 173 reconstructed IDs, two local-score stress modules and
a giant body (352 comparisons). ARM64 backend, public runtime, register-check
and the differential test passed; TinyGo 0.41.1 with Go 1.25.8 built and
compiled tiny-add. Exact selected metadata, broad execution performance and
non-default feature combinations were not independently compared here. The
shared host lock covered builds, tests and captures. Inputs are hash-verified
but are not proven identical to the historical report's artifacts. Raw samples
are `/tmp/wago-finalizer-{no-loop,no-loop-repeat,loop-gate,darwin,darwin-repeat,switch,linux,linux-darwin-only}-173.jsonl`;
image checks are `/tmp/wago-finalizer-image-parity-176.json`.

A direct 30-pair follow-up compared committed source `2418ab6e5` with the
same-caller exact-main binary at `266b67c7b947b363c04802c3500a10646dd22984`.
On the 173 reconstructed IDs, candidate/main compile ratios were 0.8709
geometric and 0.8724 arithmetic; mean workload-median compile time was
403.6 versus 447.8 microseconds. Mean workload-median peak RSS was 6.500
versus 6.959 MiB, with a geometric ratio of 0.9338. All native byte counts
matched. The same Go 1.27.1 Darwin ARM64 caller, one worker and `GOMAXPROCS=1`
were used; the shared host lock covered build and capture. The host was on AC
with a heavily active VM and other applications. This capture does not measure
execution or compare image hashes; it does not independently prove the earlier
relative-to-previous change or meet the requested targets. Raw samples and
summary are `/tmp/wago-finalizer-source-v-main-173.jsonl` and
`/tmp/wago-finalizer-source-v-main-173-summary.json`.

### Deferred control-end state on current source (discarded)

The earlier `opEnd` overlay was screened again on the current ARM64 source.
It moves branch-state and GC-root reads past the straight-line and function-end
early returns, leaving the established merge logic in place. Two Darwin Go
1.27.1 screens over the 173 reconstructed IDs, with 15 and 30 fresh-process
pairs respectively, gave candidate/control geometric ratios of 0.9966 and
0.9943 for compile and 1.0002 and 1.0000 for peak RSS. Two Linux ARM64 Go
1.25.8 screens of 15 pairs, the second with reverse launch order, gave compile
ratios 1.0072 and 1.0019, and RSS ratios 1.0000 and 1.0036. Native sizes
matched throughout. These small mixed differences are affected by host load
and executable layout and do not establish a cross-platform improvement, so
the overlay was not retained. The previous version passed the ARM64 backend,
Wasm and public runtime suites and matched 148 native hashes, but the current
overlay's exact images, execution, feature combinations and TinyGo were not
requalified. The shared lock covered the builds and captures; the host was not
isolated. Raw samples are `/tmp/wago-end-frame-current{,-repeat}-173.jsonl`
and `/tmp/wago-end-frame-linux{,-repeat}-173.jsonl`; the overlay is
`/tmp/wago-end-frame-lazy.json`.

### Short scalar memory hint cursor (discarded)

A temporary overlay added a checked reader operation that consumes the common
two-byte, implicit-memory scalar memarg in one operation. Failure leaves the
cursor untouched so the existing module-aware classifier handles longer,
indexed and malformed cases. The ARM64 hint scanner used it in place of two
reads on a copied cursor followed by a separate advance. This prototype was
not correctness-qualified beyond the capture, nor was it checked across
memory64, multi-memory, malformed inputs, native images or execution.

Fifteen alternating fresh-process pairs for the 173 reconstructed IDs on
Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, produced
candidate/control geometric ratios of 1.0003 for compile and 0.9973 for peak
RSS; native sizes matched. These small movements are sensitive to binary
layout and host activity and do not demonstrate a compile gain, so the
overlay was not retained. The shared lock covered build and capture. Raw
samples and summary are `/tmp/wago-short-memarg-173.jsonl` and
`/tmp/wago-short-memarg-173-summary.json`; the generator and overlay are
`/tmp/wago-short-memarg-gen.py` and `/tmp/wago-short-memarg-overlay.json`.

### Validated non-code SIMD handoffs (discarded)

Three overlays explored eliminating the separate non-code SIMD walk in module
requirement analysis. A narrow version reused validated facts only for modules
with function types and no defined tables, elements or data. A wider prototype
folded byte-backed initializer SIMD detection into the existing feature walk,
retaining the old scan for unvalidated and tree-backed inputs. A third version
skipped the non-code walk only when validated function facts already proved
SIMD was required. The wide prototype needs additional conservative fallback
for ignored or malformed inactive fields; none was correctness-qualified for
all feature combinations, malformed modules, native image bytes or execution.

In separate 15-pair fresh-process screens across 173 reconstructed IDs on
standard Go 1.27.1 Darwin ARM64 with one worker, narrow, wide and known-SIMD
candidate/control compile geometric ratios were 0.9988, 1.0078 and 1.0032;
peak-RSS ratios were 0.9978, 1.0001 and 0.9978. Native sizes matched in all
screens. The small movements are subject to host activity and code layout;
none demonstrates a compile improvement, so the overlays were discarded.
The shared host lock covered builds and captures. Raw samples and summaries
are `/tmp/wago-noncode-simd-{fuse,wide,known}-173.jsonl` and adjacent
`-summary.json` files. The narrow and wide generators use the same prefixes
with `-gen.py`; all three overlays use `-overlay.json`. The local inputs are
hash-verified reconstructions, not a sealed historical artifact bundle.

### Shared import prepass probes (discarded)

Two temporary frontend overlays reduced repeated import traversal. The first
merged memory feature detection into the existing feature pass. The second also
computed the checked imported host-call slot capacity during that pass for
validated ARM64 modules, retaining the original capacity walk as fallback and
delaying its error until the original call site. The second prototype was not
qualified for all invalid inputs, feature profiles, metadata, TinyGo or guest
execution. Both retained native byte counts in the screen, but exact images
were not compared.

Fifteen alternating fresh-process pairs for each of the 173 reconstructed
workload IDs on standard Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`,
gave candidate/control compile geometric ratios of 1.0016 for the feature-only
merge and 0.9985 for the capacity handoff. Their RSS ratios were 0.9997 and
1.0004. These small mixed movements are affected by host activity and binary
layout and do not establish a compile or RSS improvement, so neither overlay
was retained. The shared host lock covered build and capture. Raw samples are
`/tmp/wago-fused-import-feature-173.jsonl` and
`/tmp/wago-import-capacity-173.jsonl`; the second generator and overlay are
`/tmp/wago-import-capacity-fuse-gen.py` and
`/tmp/wago-import-capacity-overlay.json`.

## ARM64 paired constant emission probe (2026-12-06)

An experimental encoder emitted the two move-wide instructions for a 32-bit
constant with one buffer extension, preserving individual register-write events
when `wago_regalloccheck` is enabled. The normal and register-check encoder
tests passed. Against the unchanged production compiler (`ad8e51742`), 15
alternating fresh-process pairs per workload across the 173 locally
reconstructed inputs measured a 0.9967 compile-time geometric mean ratio and
a 1.0024 mean peak RSS ratio. Native code sizes matched; full byte parity was
not checked. The host was on AC power and running a busy virtual machine and
desktop processes, so these small differences are not conclusive. This did not
justify the extra encoder path, and the candidate was discarded. Raw samples
and the host audit are `/tmp/wago-movepair-173.jsonl` and
`/tmp/wago-movepair-audit.txt`.

## Current-source lazy block-end state repeat

The earlier lazy block-end state overlay was reapplied on current production
source, retaining intervening loop-recipe facts. ARM64 backend, Wasm compiler,
public runtime and register-check backend tests passed. Two independent
30-pair fresh-process captures per workload across the 173 locally
reconstructed IDs gave candidate/control compile geometric ratios of 0.9970
and 1.0136, and peak-RSS geometric ratios of 1.0046 and 1.0050. Native image
sizes matched. The earlier 148-input screens do not establish an improvement
on the current code, so the candidate was discarded; exact images and
execution were not requalified. The host had active background work. The
shared lock covered build, tests and captures. Raw captures and audits are
`/tmp/wago-lazy-end-current{,-repeat}-173.jsonl` and
`/tmp/wago-lazy-end-current{,-repeat}-audit.txt`.

## Fresh-process garbage collection ablation

The repeated Linux compile profile showed garbage-collector and write-barrier
work, but repeated warm compilation is not the requested cold path. A
diagnostic used the same standard-Go 1.27.1 Darwin ARM64 public compile binary
(`b359c1b32fe07d45e4700bfaa55e38da47dbc0936309ab6807bffb910b575279`)
through matching shell `exec` wrappers, with default GC in one and `GOGC=off`
in the other. The wrappers' startup can affect process high-water RSS, and the
environment affects runtime behavior; this is not a production configuration
or a direct accounting of all allocation costs.

Across 15 alternating fresh-process pairs for each of 173 locally reconstructed
IDs, disabled/default geometric ratios were 0.9992 for compile time and
1.0003 for peak RSS; native sizes matched. CoreMark, yyjson and PCRE2 compile
median ratios were 0.9977, 0.9996 and 1.0079 respectively. A VM and desktop
processes were active. These noisy results do not show that GC cycles account
for a material cohort-wide share of fresh-process compile latency, and they do
not justify changing the host application's global GC policy. They do not rule
out gains from reducing allocations, clearing, write barriers, or larger-module
work. The shared host lock covered the capture; raw samples and host audit are
`/tmp/wago-gc-off-173.jsonl` and `/tmp/wago-gc-off-audit.txt`.

## Fused module SIMD summary (discarded)

The serial hint builder was tested with module SIMD presence accumulated while
each existing function hint was stored, eliminating its later pass over the
function summaries. The parallel path retained its own summary walk. ARM64
backend and Wasm compiler tests passed. In independent 15- and 30-pair
fresh-process captures over the 173 locally reconstructed IDs, compile
geometric ratios against current production were 0.9924 and 0.9963; peak-RSS
ratios were 1.0054 and 1.0051. Native sizes matched; byte images, execution,
and all feature profiles were not requalified. Host activity and executable
layout can affect these small movements. The change was discarded because it
did not improve both target metrics. The shared lock covered tests, build and
each capture. Samples and audits are `/tmp/wago-simd-summary-fused-173.jsonl`,
`/tmp/wago-simd-summary-repeat-173.jsonl`,
`/tmp/wago-simd-summary-fused-audit.txt`, and
`/tmp/wago-simd-summary-repeat-audit.txt`.

## Explicit worker-resolution scan (discarded)

A public compile-path prototype skipped summing the lengths of all function
bodies when an explicit worker policy already determines that the size cannot
affect the worker count. Adaptive policy retained the original scan. The
worker-policy and public runtime tests passed. Independent 15- and 30-pair
Darwin ARM64 fresh-process captures over the 173 reconstructed IDs measured
candidate/control compile geometric ratios of 0.9918 and 0.9936, and
peak-RSS ratios of 1.0029 and 1.0026. Native sizes matched. These small changes
are sensitive to host activity and executable layout; exact native hashes,
other feature profiles and execution were not requalified. The source change
was discarded because the screen did not improve both requested metrics. The
shared host lock covered tests, build and captures. Raw samples and audits are
`/tmp/wago-worker-resolve{,-repeat}-173.jsonl` and
`/tmp/wago-worker-resolve{,-repeat}-audit.txt`.

The same worker-resolution change was later rebuilt from the source form with
an explanatory comment. The worker-policy and public runtime suites passed,
and all 352 native-image comparisons across the reconstructed cohort and
stress inputs matched under default and explicit bounds. A 30-pair repeat of
that build measured a 0.9994 compile geometric ratio and 1.0050 peak-RSS
ratio. The earlier compile improvement did not reproduce, so the change was
again discarded. These captures do not qualify full execution parity. Samples,
image receipt and audit are `/tmp/wago-worker-final-173.jsonl`,
`/tmp/wago-worker-final-image-parity.json`, and
`/tmp/wago-worker-final-audit.txt`.

## Expanded binary selector shape gate (discarded)

An ARM64 prototype checked once for a deferred binary operand and used that
fact to bypass tree selectors that require one. It retained their ordering and
the existing general lowering. ARM64 backend, public runtime and register-check
backend suites passed. Fifteen alternating fresh-process pairs per workload
across 173 reconstructed IDs measured candidate/control geometric ratios of
0.9962 for compile time and 1.0025 for peak RSS. Native sizes matched; exact
images, metadata, execution and other feature profiles were not requalified.
Host activity and executable layout limit precision. This expanded gate was
discarded rather than retaining extra hot-path checks on mixed evidence. The
shared lock covered build, tests and capture; raw samples and audit are
`/tmp/wago-shape-expanded-173.jsonl` and
`/tmp/wago-shape-expanded-audit.txt`.

## Loop recipe prefix handoff (discarded)

A serial ARM64 prototype collected the results and exact work charges of the
integer-load and integer-word recipe prefix screens while an existing
loop-local/call scan was already decoding that loop. A completed scan with a
matching source offset could bypass a rejected prefix; incomplete scans,
matching prefixes and changed offsets retained the original path. Each
screen's eligibility and remaining work budget were still checked at its
original position. This is bounded loop metadata, not an instruction IR.

Focused tests covered rejected prefixes, immediate bytes, nested blocks, the
24-op limit and near-exhausted or exhausted budgets. Backend and public
runtime suites passed before the source-offset guard was added; focused tests
passed again after it. Fifteen alternating fresh-process pairs over the 173
locally reconstructed IDs measured candidate/control geometric ratios of
1.0075 compile and 1.0072 peak RSS. Native sizes matched; exact image bytes,
execution, all malformed inputs and feature profiles were not qualified. The
prototype was discarded: bookkeeping did not pay for the avoided scans in
this screen. Host activity and executable layout affect small differences.
The shared lock covered builds, tests and capture. Patch, raw samples and
audit are `/tmp/wago-loop-prefix-handoff.patch`,
`/tmp/wago-loop-prefix-handoff-173.jsonl`, and
`/tmp/wago-loop-prefix-handoff-audit.txt`.

A refreshed Linux ARM64 weighted warm-compile profile of current source
sampled 22.22 seconds over 148 workloads with one worker. `bodyLoop` was 53.9%
cumulative, `emitPlainStep` 32.5%, `opBlock` 10.0%, and `finalizePeepholes`
7.1%; these stacks overlap. The profile is a hotspot guide, not cold latency
or RSS. It also avoids stale source-line mapping from a profile captured before
compiler files moved. Build and profile used the shared lock separately. The
binary and profile are `/tmp/wago-current-source-linux-profile` and
`/tmp/wago-current-source-linux.cpu`.

## Local-fact diagnostic gate (discarded)

An ARM64 prototype explicitly gated local-fact statistics bookkeeping with
the existing compile-time diagnostics flag. Fact computation remained active;
the normal build no longer contained an out-of-line `applyFactsForLocal`
symbol. ARM64 backend, public runtime and `wago_codegenstats` backend suites
passed. Fifteen alternating fresh-process pairs per reconstructed workload
measured candidate/control geometric ratios of 0.9931 compile and 1.0050 peak
RSS; native sizes matched. Host load and executable layout limit precision.
Exact native bytes, execution and other build profiles were not requalified,
and the candidate was discarded on the mixed result. The shared lock covered
tests, build and capture. Samples and audit are
`/tmp/wago-local-facts-gate-173.jsonl` and
`/tmp/wago-local-facts-gate-audit.txt`.

## ARM64 parallel operand-node retention budget

ARM64 now divides its 1 MiB retained operand-node budget among workers in a
module. A function can temporarily exceed its share; overflow chunks are
discarded at its boundary, and the mapped arena's cursor is rewound to the end
of retained mapped chunks. This is a per-module bound on retained node backing,
not a bound on concurrent giant functions, all scratch, other concurrently
compiled modules, or process RSS. Mapping budgets are page-aligned; workers
with less than a page use heap backing. The worker count is capped only when
the requested count could not fit even the minimum chunk for each worker.

On Darwin ARM64, Go 1.27.1, one worker, 15 alternating fresh-process pairs for
each of 173 locally reconstructed workloads compared this change to the
preceding production source `ad8e51742`. Geometric ratios were 1.0002 compile
time and 1.0100 peak RSS (mean workload-median RSS 6.53 versus 6.46 MiB).
Native image sizes matched. Process-wall geometric ratio was 0.9977, including
launcher and startup. This is a small serial RSS regression in this capture,
not evidence of a single-worker memory win. Host activity and binary layout
limit attribution; the reconstructed artifacts are not proven identical to
the historical sealed corpus. Samples and host audit are
`/tmp/wago-node-budget-compact-173.jsonl` and
`/tmp/wago-node-budget-compact-audit.txt`.

Targeted ARM64 tests cover repeated heap and mapped overflow, mapping cursor
rewind, aggregate retained chunk capacities across four workers, and
serial/parallel deterministic output on the existing fixtures. The compact
candidate also matched exact-main native image hashes in 352 comparisons:
173 workloads and three stress inputs, each with default and explicit bounds.
That image check used one worker; it does not establish complete metadata or
execution parity. Its receipt is `/tmp/wago-node-budget-compact-image-parity.json`.

A subsequent direct comparison of committed production source `71fca8bb1`
against exact main `266b67c7b947b363c04802c3500a10646dd22984` used the same
caller, Go 1.27.1 on Darwin ARM64, one worker, and 15 alternating fresh-process
pairs for each of the 173 reconstructed IDs. Candidate/main geometric ratios
were 0.8849 compile time and 0.9388 peak RSS; arithmetic means of the
per-workload ratios were 0.8861 and 0.9389. Mean workload-median compile time
was 416 versus 458 microseconds, and mean workload-median RSS was 6.53 versus
6.95 MiB. The process-wall geometric ratio was 0.9956, including launcher,
startup and other non-compile work. Native code sizes matched. Exact image
hashes were separately checked as above; this capture does not measure guest
execution. The machine had background activity and the inputs are locally
reconstructed. Raw samples and audit are `/tmp/wago-node-budget-v-main-173.jsonl`
and `/tmp/wago-node-budget-v-main-audit.txt`.

## Validation memory-admission handoff (discarded)

A prototype recorded explicit indexed memory operations during authoritative
validation, allowing frontend admission to avoid rescanning ordinary memory
bodies when the frontend disables multi-memory. It preserved the contextual
scanner for explicit zero memargs, nonzero memory indices, memory64 and other
incomplete cases. Focused tests covered scalar and SIMD memargs, restricted
validation, memory size, fill and copy. Frontend, validator, ARM64 backend and
public runtime suites passed; the focused tests were repeated after adding
explicit SIMD and nonzero-index cases.

This does not remove a scan from the default public path: its frontend already
enables multi-memory, so the original admission gate already skips that scan.
Fifteen paired fresh-process samples per 173 reconstructed IDs on Darwin
ARM64, standard Go 1.27.1, one worker, gave candidate/control geometric ratios
1.0017 for compile time and 1.0022 for peak RSS. Native sizes matched; native
images and execution were not checked. Host activity included a busy VM and
browser, so small differences are uncertain. The prototype was discarded.
Patch, samples and audit: `/tmp/wago-indexed-memory-proof.patch`,
`/tmp/wago-indexed-memory-proof-173.jsonl`, and
`/tmp/wago-indexed-memory-proof-audit.txt`.

## ARM64 control scratch retention

At a function-attempt boundary ARM64 releases its control frames and their
linked merge, extra, and root sidecars together if any backing exceeds its
share. Each share is at most 64 KiB and is divided across parallel workers;
parallel initial frame reservations are capped to that share too. Active
functions can temporarily exceed the cap. This limits the capacities of these
four retained backings, not allocator rounding, objects referenced by them,
other scratch, concurrent modules, or peak process RSS. Releasing them as a
unit prevents stale frame merge indices from referencing a discarded sidecar.
Diagnostic peak counts are captured before discarding an oversized backing.

Two 15-pair Darwin ARM64 Go 1.27.1 single-worker screens across 173 locally
reconstructed IDs gave candidate/control geometric compile ratios 1.0022 and
1.0034, with peak-RSS ratios 0.9980 and 0.9981. Native sizes matched. The
second build included the peak-count fix but preceded a parallel-only initial
reservation cap. A generated deep-control function followed by a large memory
function showed 0.9757 compile and 0.9736 RSS in an initial nine-pair screen;
a separate 30-pair repeat gave 0.9989 and 1.0000. The repeat does not support
claiming a peak-RSS or compile-time gain on that fixture. Host activity limits
the precision of these small results. The fixture generator is
`scripts/compilemem/experiments/control-retention/generate.py`.

The ARM64 backend, public runtime, diagnostic and register-check suites passed;
focused tests exercise discard and diagnostic accounting and compare serial
with four-worker output after deep functions. On the final source, 354
default/explicit-bounds native image comparisons against exact main matched:
173 reconstructed IDs and four stress inputs. This does not establish full
metadata or execution parity. Raw captures are
`/tmp/wago-control-budget-{173,final-173,deep,deep-repeat}.jsonl`; the final
image receipt is `/tmp/wago-control-budget-final2-image-parity.json`.

## Default ARM64 switch specialization diagnostic

A temporary overlay fixed 116 simple environment switches to their default
values while retaining default optimization bindings. This deliberately
removed nondefault environment behavior and was not a production candidate.
Fifteen fresh-process pairs per reconstructed workload, Go 1.27.1 on Darwin
ARM64 with one worker, gave candidate/control geometric ratios of 1.0154 for
compile time and 1.0049 for peak RSS; native sizes matched. Mach-O instruction
text was 24,144 bytes smaller, but that is not a residency measurement. The
host was not isolated, and exact images and execution were not checked. This
does not support removing the switches to meet the targets. Generator,
limitations and raw-sample locations are in
`scripts/compilemem/experiments/constant-switches/README.md`.

## Current-branch oracle refresh

After the operand and control retention changes, adapters built with Go 1.27.1
on Darwin ARM64 from exact main `266b67c7b947b363c04802c3500a10646dd22984`
and branch source `ab9453404` each passed one steady-execution result-oracle
trial for all 173 reconstructed contracts. This is a correctness screen, not
an execution parity measurement. The runner's old summary failed on two
zero-duration measured samples after writing all receipts; the independent
oracle verifier checked all 346 receipts. The runner now records zero counts
and marks the affected ratios unavailable instead of dividing by zero or
silently omitting samples. The capture is `/tmp/wago-control-cap-oracles-173/`.
The host lock covered the build and run; these locally reconstructed artifacts
are not proven to be the historical sealed bundle.

The repository-wide `go test ./...` suite subsequently passed on Darwin ARM64
at branch source `87479687f` using Go 1.25.8 and TinyGo 0.41.1. A first run
with Go 1.27.1 passed the other packages but failed the standalone TinyGo
builds because TinyGo 0.41.1 accepts Go versions only through 1.26. Both runs
used the shared host lock. Logs are `/tmp/wago-current-control-cap-full-go125.log`
and `/tmp/wago-current-control-cap-full-suite.log`.

## Transient and branch-table scratch retention

A prototype summed the capacities of the ARM64 worker's flat temporary vectors
after every function attempt and dropped them together over a per-worker share.
It also cleared interval aliases and linked control owners, and tracked
function-boundary vector capacity separately from maps, nested pools and
in-function peaks. Focused diagnostics confirmed that a 70,000-entry branch
table released its 280,000-byte label vector. Two fresh-process screens on
the 173 reconstructed IDs, with 15 and 30 pairs respectively, measured
candidate/control compile geometric ratios 1.0148 and 1.0076, and RSS ratios
1.0019 and 1.0019. A 20-pair synthetic large-table-followed-by-memory screen
gave 1.0141 compile and 1.0033 RSS. Native sizes matched. The aggregate
prototype was discarded: the per-function accounting added cost without a
measured peak-RSS improvement. Patch and samples are
`/tmp/wago-transient-budget.patch`, `/tmp/wago-transient-budget{,-repeat}-173.jsonl`,
and `/tmp/wago-transient-budget-stress.jsonl`.

A narrower implementation drops only oversized branch-table label backing when
that instruction completes, using one quarter of the worker's operand budget
as its retention limit. Ordinary tables retain their backing; active tables may
exceed the limit. This is not a cap on all transient scratch. A 30-pair screen
of the same synthetic fixture gave candidate/control ratios 1.0217 compile and
0.9992 peak RSS; a 15-pair ordinary-cohort screen gave 1.0023 and 1.0007.
Neither screen demonstrates a speed or peak-RSS improvement. The fixture is
reproduced with `scripts/compilemem/experiments/control-retention/generate_branch_table.py`.
Backend, public runtime and register-check suites passed; focused checks cover
ordinary, serial-oversized and parallel-share-oversized tables. These screens
used Go 1.27.1, Darwin ARM64 and one worker. The host was not isolated, and the
ordinary artifacts are reconstructed. Samples are `/tmp/wago-label-retention-173.jsonl`
and `/tmp/wago-label-retention-stress.jsonl`. Native image hashes matched exact
main across the 173 IDs and the synthetic fixture, under both default and
explicit bounds (348 comparisons); receipt:
`/tmp/wago-label-retention-image-parity.json`. This is not full metadata or
execution parity.

## Dense branch-table emission

ARM64 now extends the zeroed jump-table placeholder region in one append and
reuses each resolved stub offset for target tracking and patching. The table is
still zero-filled before stub emission, and the existing order of stubs,
targets, fixups and lowering decisions is unchanged. On the synthetic
70,000-entry branch table followed by a memory-heavy function, 30 fresh-process
pairs of the combined source versus `efe6506d2` gave a 0.9722 compile-time
ratio and 0.9984 peak-RSS ratio. Two earlier 30-pair screens of the bulk-only
version gave compile ratios 0.9672 and 0.9632 with unchanged median peak RSS.
These are synthetic large-table results, not a full-cohort gain.

For the combined source, 15 and 30 alternating pairs per reconstructed
workload gave candidate/control geometric compile ratios 1.0073 and 0.9941,
with peak-RSS ratios 1.0002 and 1.0001. The contradictory small timing changes
do not establish a cohort-wide gain. All 348 native-image comparisons against
exact main matched (173 reconstructed IDs and the synthetic fixture, both
bounds modes). Backend, public runtime and register-check suites passed; an
execution test exercises a 70,000-entry dense table with repeated targets and
the default branch. TinyGo 0.41.1 with Go 1.25.8 built the Linux ARM64 public
compile probe and compiled the synthetic module; LLVM emitted reserved-register
clobber warnings. That smoke does not establish full TinyGo execution parity.

Measurements used standard Go 1.27.1 on Darwin ARM64 with one worker. The host
had background activity; the local cohort is not proven identical to the
historical sealed bundle. Captures are `/tmp/wago-brtable-combined-{173,repeat-173,stress}.jsonl`,
`/tmp/wago-bulk-brtable-stress{,-repeat}.jsonl`, and
`/tmp/wago-bulk-brtable-image-parity.json` while available.


## Branch-label decode batching experiment

A discarded prototype batched ARM64 branch-table label decoding, using a
one-byte fast path and the existing checked reader for other encodings. A
second variant also batched the validator's direct branch-label reads. Focused
tests compared both paths with individual checked reads, including mixed,
truncated and malformed encodings; the ARM64 branch-table and validator tests
passed. No execution-speed parity or full metadata comparison was performed.

Against `b1c460889`, the emission-only variant gave geometric compile and peak
RSS ratios of 0.9964 and 0.9997 in 15 fresh-process pairs for each of the 173
reconstructed workloads. The combined validator and emission variant gave
1.0151 and 0.9999 in another 15-pair screen. Their native sizes matched. On the
70,000-label synthetic stress module, the combined variant gave 0.9872 compile
and 0.9951 peak RSS ratios over 30 pairs. These small and inconsistent results
do not justify retaining the additional decoding paths. Measurements used
standard Go 1.27.1 on Darwin ARM64 with one worker and the shared host lock;
background CPU activity was substantial, and the reconstructed inputs are not
proven identical to the historical sealed artifacts. The prototype and focused
tests are saved under `/tmp/wago-batch-branch-labels.patch`,
`/tmp/wago-reader-u32s-test.go` and `/tmp/wago-branch-labels-batch-test.go`;
raw samples are `/tmp/wago-batch-label-173.jsonl`,
`/tmp/wago-batch-label-stress.jsonl`, `/tmp/wago-batch-both-173.jsonl` and
`/tmp/wago-batch-both-stress.jsonl` while available.

## Linear planner workspace clearing experiment

A discarded ARM64 prototype set only the live owner and work budget on entry
to the linear integer planner, relying on its existing full clear on exit and
scratch recovery rather than clearing the pointer-bearing workspace twice.
The backend and public runtime suites passed. Fifteen alternating fresh-process
pairs per reconstructed workload against `b1c460889` gave geometric compile
and peak RSS ratios of 0.9992 and 0.9989; native sizes matched. Exact images,
execution, and all recovery paths were not separately qualified. The small
movement does not justify the less direct reset invariant. Measurements used
standard Go 1.27.1, Darwin ARM64, one worker, and the shared host lock; host
activity and executable layout limit precision. The raw sample, audit and
patch are `/tmp/wago-linear-workspace-173.jsonl`,
`/tmp/wago-linear-workspace-audit.txt`, and `/tmp/wago-linear-workspace.patch`
while available. The local inputs are reconstructed, not verified as the
historical sealed bundle.

## Decoded local-address proof state

The ARM64 local-address bounds proof now consumes decoded opcode/immediate
pairs through a function-local state object. The existing source walk still
feeds that state; no scan has yet been removed. This is preparation for testing
a handoff from an existing decoded walk, with the old path available until a
handoff is qualified. The reducer keeps only adjacent-producer facts and
invalidates bounds and alignment monotonically; a focused test covers
alignment, a shifted bound, unknown writes and exhaustion.

The backend, public runtime, register-check backend and focused codegen-stats
tests passed. Native image hashes matched the preceding branch in all 346
comparisons across the 173 reconstructed IDs with default and explicit bounds.
Fifteen fresh-process pairs under explicit bounds, Go 1.27.1 on Darwin ARM64,
one worker and the shared lock, gave candidate/control geometric ratios of
1.0020 compile and 1.0017 peak RSS. This intermediate refactor does not
establish a performance improvement. Host activity and executable layout limit
precision; exact metadata, full execution timings, TinyGo, and historical
artifact identity were not established. Captures and audit are
`/tmp/wago-decoded-bounds-explicit-173.jsonl`,
`/tmp/wago-decoded-bounds-explicit-audit.txt`, and
`/tmp/wago-decoded-bounds-image-parity.json` while available.

## Local-address proof hint handoff (discarded)

A serial ARM64 prototype fed the local-address proof from the decoded hint walk
and retained at most 128 function summaries in a charged sidecar. Guard-page,
parallel-hint, unsupported and oversized cases retained the original scan.
An initial worker diagnostic caught a necessary inlining fallback: the
backend can add locals after the hint walk, so a proof for the original local
set cannot describe the expanded one. After requiring the original and final
local counts to match, the backend, public runtime, and combined register-check
and codegen-stats suites passed. The serial-only sidecar makes scratch totals
differ from parallel scans; the diagnostic comparison was adjusted in the
prototype to permit that storage difference. All 346 default and explicit
bounds native-image hashes matched the preceding branch in an earlier build;
that check preceded the final local-count guard and is not a qualification of
all inlining or malformed-input cases.

Fifteen alternating fresh-process pairs per reconstructed workload, Go 1.27.1
on Darwin ARM64 and one worker, measured candidate/control geometric compile
and peak RSS ratios of 1.0063 and 1.0078 under explicit bounds, and 1.0057 and
1.0118 with default bounds. Native byte counts matched. Background activity and
binary layout limit precision. Neither screen supports a compile improvement,
and default mode should not incur bookkeeping for an explicit-bounds proof,
so the handoff was discarded. It did not qualify execution timing, metadata,
TinyGo or all feature profiles. The shared host lock covered tests and captures;
prototype and samples are `/tmp/wago-bounds-handoff.patch`,
`/tmp/wago-bounds-handoff-{explicit,default}-173.jsonl`, and
`/tmp/wago-bounds-handoff-image-parity.json` while available. The inputs are
locally reconstructed and not proven identical to the historical sealed corpus.

After discarding the handoff, the preparatory proof-state refactor was also
reverted: it no longer has a production consumer and its intermediate screen
did not show a compile-time gain. The experiment remains reproducible from
commit `09f61ae92` and the saved handoff patch above.

## Direct deferred-op dispatch (discarded)

A temporary ARM64 prototype dispatched deferred operations with one direct
opcode switch instead of sequential classification helpers. It retained the
same lowering calls and sign-extension feature gate. Backend, public runtime,
and register-check backend suites passed. The linked host `condense` symbol
was 320 bytes versus 368 bytes in the control; symbol size is not an RSS or
latency measurement.

Thirty alternating fresh-process pairs per reconstructed workload using Go
1.27.1 on Darwin ARM64, one worker and the shared lock measured geometric
candidate/control ratios of 1.0027 compile and 0.9970 peak RSS. Native sizes
matched, but image hashes, metadata, execution timing, TinyGo, and all feature
profiles were not checked. Background activity and binary layout limit
precision. This does not establish a compile-time gain, so the duplicated
classification was discarded. The patch, raw samples and host audit are
`/tmp/wago-condense-dispatch.patch`, `/tmp/wago-condense-dispatch-173.jsonl`,
and `/tmp/wago-condense-dispatch-audit.txt` while available. The inputs are
locally reconstructed and not verified as the historical sealed corpus.
## wasm.fyi adapter lifecycle screen

On the local 163-contract snapshot (source manifest SHA-256
`8ce77137a33efb8c001bbe140d3794218fa18d9874738b6571155a933f013a44`),
12 alternating fresh-process pairs per contract used the wasm.fyi Wago adapter
to compile, instantiate and make one checked call. All results matched their
oracles. The adapters used standard Go 1.27.1 on Darwin ARM64 with
`GOMAXPROCS=1`, one function worker, deferred bounds checks and the platform's
built-in signal-backed guard pages. The geometric and arithmetic means of the per-contract median paired
candidate/main ratios were 1.0022 and 1.0024 respectively. The means of the
per-contract median elapsed times were 2.573 ms for main and 2.577 ms for the
branch. Timing includes adapter startup after process creation, file reading,
JSON communication, compilation, instantiation and the first call. It does not
measure steady execution independently or include process teardown.

The largest observed paired median ratios were 1.0561 for document edit
distance and 0.9508 for reverse complement; these are unconfirmed outliers.
The host was on AC power, with a VM and desktop applications active, so this
screen cannot establish a small performance difference or full execution
parity. The shared lock covered the capture. Raw receipts, summary and host
audit are `/tmp/wago-wasmfyi-official-e2e-163.jsonl`,
`/tmp/wago-wasmfyi-official-e2e-163-summary.json`, and
`/tmp/wago-wasmfyi-official-e2e-audit.txt` while available. This snapshot is
local and is not asserted to be the published wasm.fyi corpus.

## Source-order local and constant addition screen

An experimental ARM64 overlay batched a `local.get`, one-byte `i32.const`,
and `i32.add` sequence while retaining the existing lowering calls and
conservative fallbacks. Backend and public runtime tests passed. Both baseline
and overlay passed 512 signed-immediate cases and four cases in a 70,000-update
body. A separate fixture also passed three checks that a store remains visible
after a trap, for both baseline and overlay.

Thirty alternating fresh-process pairs for each of 163 locally sourced,
hash-checked wasm.fyi contracts on Go 1.27.1 Darwin ARM64 with one worker and
`GOMAXPROCS=1` gave candidate/current geometric ratios of 1.0038 compile and
0.9981 peak RSS. Mean workload-median peak RSS was 6.381 MiB versus 6.368 MiB;
native byte counts matched. Exact native images, metadata, all feature
profiles, guest timing and TinyGo were not qualified. The host was on AC with
a VM and desktop activity. The shared lock covered the tests and capture.
These noisy results do not show a compile improvement, so this version is not
promoted.
Samples and summary are `/tmp/wago-local-const-add-163.jsonl` and
`/tmp/wago-local-const-add-163-summary.json` while available.

A variant checked the next opcode before calling the batching helper. The
backend and public runtime suites passed. In another 30-pair screen on the
same 163 contracts, candidate/current geometric ratios were 1.0028 compile
and 0.9982 RSS, with equal native byte counts. The shared lock covered tests
and capture; the host was not isolated from background activity. Exact image
bytes, guest timing, metadata, TinyGo and all feature profiles were not
qualified. This variant also did not show a compile gain and was discarded.
Samples and summary are `/tmp/wago-local-const-precheck-163.jsonl` and
`/tmp/wago-local-const-precheck-163-summary.json` while available.

## Padded operand-node layout screen

An ARM64 overlay padded operand nodes from 24 to 32 bytes to test whether
cheaper power-of-two indexing outweighed the additional storage. The initial
cached chunk grew from 6 to 8 KiB. With the size assertions adjusted for the
overlay, backend and public runtime tests passed.

Thirty alternating fresh-process pairs per local 163-contract workload on Go
1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, gave candidate/current
geometric ratios of 1.0062 compile and 1.0013 peak RSS. Native byte counts
matched. Exact images, guest timing, metadata, TinyGo and all feature profiles
were not qualified. The shared lock covered tests and capture; host background
activity and executable layout limit precision. This did not demonstrate a
compile improvement and the overlay was discarded. Samples and summary are
`/tmp/wago-padded-operand-163.jsonl` and
`/tmp/wago-padded-operand-163-summary.json` while available.

## Shared ARM64 vector-recipe eligibility

Commit `226873da384b422d38376ad7b425d156daaf17d9` evaluates common
prerequisites once for seven loop-vector recipes, retaining recipe-specific
checks and the existing position of byte reduction. ARM64 backend and public
runtime tests, plus backend `wago_regalloccheck` and `wago_codegenstats`
configurations, passed.

On the local 163-contract snapshot, 30 and 60 paired fresh-process screens of
the overlay gave candidate/current compile geometric ratios of 0.9911 and
0.9946, with RSS ratios of 1.0005 and 1.0010. A separate 60-pair capture of the
committed production source gave ratios of 0.9862 compile and 0.9985 RSS.
The latter's mean workload-median RSS was 6.380 MiB for the previous branch
and 6.370 MiB for the candidate. All native code byte counts matched; the
production source additionally matched all 326 native images in default and
explicit bounds modes. These comparisons use standard Go 1.27.1 on Darwin
ARM64, `GOMAXPROCS=1` and one function worker. The shared lock covered tests,
builds and captures. Background VM and desktop activity and binary layout
limit the precision of these small changes; image equality is not an execution
timing or metadata test. TinyGo and every feature profile have not been
requalified. Captures, summaries and image receipt use the prefix
`/tmp/wago-vector-production-163` and
`/tmp/wago-vector-production-image-parity-163.json` while available.

## Direct main comparison after shared vector guard

On the local 163-contract snapshot, exact main
`266b67c7b947b363c04802c3500a10646dd22984` and branch production
`226873da384b422d38376ad7b425d156daaf17d9` were measured with 60
alternating fresh-process pairs per contract. Standard Go 1.27.1 on Darwin
ARM64 used `GOMAXPROCS=1` and one function worker. Branch/main geometric and
arithmetic means of workload-median compile ratios were 0.8780 and 0.8785;
mean workload-median compile times were 207.4 and 183.1 microseconds. Mean
workload-median process peak RSS was 6.847 and 6.369 MiB; the geometric RSS
ratio was 0.9303. Native byte counts matched. This is compile-process peak RSS,
not instantiation or guest RSS. The shared lock covered capture; the host was
on AC with a VM and desktop activity. Captures and summary are
`/tmp/wago-vector-production-vs-main-163.jsonl` and
`/tmp/wago-vector-production-vs-main-163-summary.json` while available.

A separate 12-pair-per-contract adapter lifecycle screen with ten call samples
per launch passed the final result oracle in every run. Its branch/main
geometric and arithmetic ratios were 1.0008 and 1.0012; mean workload-median
estimates were 2.617 and 2.618 ms. The estimate includes process startup after
creation, protocol, compilation, instantiation and first call, subtracts later
timed calls, and is clamped to the measured phase sum. The adapter checks the
last call result, not every intermediate invocation. Two workloads had
zero-duration steady samples, so no complete steady mean is reported. The
individual lifecycle outliers ranged from 0.9234 to 1.0927 and are unconfirmed.
Host activity and short samples limit precision. Samples, summary and host
audit use the prefix `/tmp/wago-vector-official-e2e-163` and
`/tmp/wago-vector-official-e2e-audit.txt` while available.

## Batched pure-call steady diagnostic

The two contracts with zero-duration steady samples in the adapter screen,
`micro/tiny-add` and `calls/host-to-wasm`, are pure addition functions. A
separate hash-checked adapter diagnostic used 30 alternating fresh-process
pairs, three warmups and ten samples of 1,000 calls per sample. It checked the
final exact result in each launch and used the median of the last nine samples.
Median paired branch/main ratios were 0.9746 and 0.9866 respectively. The
median per-launch medians were 23.02 versus 22.54 ns/call for tiny-add, and
18.75 versus 19.79 ns/call for host-to-wasm; these independently aggregated
medians need not yield the paired ratios. Host activity and short samples
limit precision. This two-contract diagnostic does not establish the full
corpus's steady execution mean or verify each intermediate result. The shared
host lock covered the capture; raw receipts and audit are
`/tmp/wago-micro-steady-163.jsonl` and `/tmp/wago-micro-steady-audit.txt`
while available.

## Loop-weight lookup screen (discarded)

An ARM64 overlay replaced repeated multiplication in the loop hotness weight
helper with a bounded table. Backend and public runtime tests passed, including
negative, zero, each supported depth and over-limit depth. Thirty alternating
fresh-process pairs for each local 163-contract workload on Go 1.27.1 Darwin
ARM64, `GOMAXPROCS=1` and one worker, measured candidate/current geometric
ratios of 1.0099 compile and 1.0047 peak RSS, with matching native byte counts.
The shared lock covered the test and capture; the host was not isolated.
Exact native images, metadata, execution timing, TinyGo and every build profile
were not qualified. This did not demonstrate a gain and was discarded. Raw
samples and summary are `/tmp/wago-loop-weight-table-163.jsonl` and
`/tmp/wago-loop-weight-table-163-summary.json` while available.

## Binary lowering opcode cache

Commit `20c48fcbb9a182cf06738e80d1a460d38e928b3f` reads the parent binary
operation once during ARM64 lowering. Existing selectors retain their order;
successful selectors return, and failed selectors must leave the parent's
operation intact. A diagnostic overlay checked that invariant at each cached
use while running the backend and public runtime suites and compiling all 163
local artifacts. This does not prove it for every possible input.

The normal, register-check and codegen-statistics backend suites and public
runtime suite passed. Two 30- and 60-pair overlay screens gave candidate/current
compile geometric ratios of 0.9973 and 0.9951 with RSS ratios of 1.0000 and
1.0001. A separate 60-pair screen of the committed production build measured
0.9951 compile and 0.9999 peak RSS. All native byte counts matched, and the
production build matched all 326 default and explicit bounds native images.
The local snapshot, Go 1.27.1 Darwin ARM64, `GOMAXPROCS=1`, one worker and
shared host lock were used. Background activity and host binary layout limit
precision; exact image equality does not establish execution timing or metadata
parity. TinyGo and every feature profile were not requalified. Raw capture,
summary and image receipt are `/tmp/wago-binary-cache-production-163.jsonl`,
`/tmp/wago-binary-cache-production-163-summary.json`, and
`/tmp/wago-binary-production-image-parity-163.json` while available.

## Direct main comparison after binary opcode cache

Exact main `266b67c7b947b363c04802c3500a10646dd22984` and branch production
`20c48fcbb9a182cf06738e80d1a460d38e928b3f` were compared on the local 163
hash-checked contracts in 60 alternating fresh-process pairs each. Standard Go
1.27.1 Darwin ARM64, `GOMAXPROCS=1` and one worker gave branch/main geometric
and arithmetic compile ratios of 0.8656 and 0.8662. Mean workload-median
compile times were 207.5 and 180.8 microseconds. Mean workload-median
compile-process peak RSS was 6.847 and 6.369 MiB, with geometric ratio 0.9301.
Native byte counts matched. The shared lock covered capture, but the host was
not isolated. This is not an execution-time measurement; images were compared
separately to the preceding branch. Raw capture and summary are
`/tmp/wago-binary-production-vs-main-163.jsonl` and
`/tmp/wago-binary-production-vs-main-163-summary.json` while available.

## Native branch patch-wrapper census

An instrumented ARM64 overlay recorded site and target pairs at the backend's
`patchBranch19` and `patchBranch26` wrappers, then independently decoded the
finished native words at finalizer entry. It omitted functions marked as
containing opaque fragments and counted only direct branch destinations inside
the function. The local 163-contract snapshot yielded 472 scanned finalizer
invocations, 219,848 native bytes and 3,924 in-range direct branches. Of those
branches, 3,166 had matching wrapper records and none had a recorded but
different target. Of 172 invocations with at least one such branch, only 11
had complete wrapper coverage; another 300 had no in-range direct branches.
Four contracts produced no census rows, including any skipped opaque cases.

This is a diagnostic count, not a timing or RSS measurement. It does not prove
that any target inventory is safe for rewriting: direct encoder patches,
other branch forms, late changes, entry offsets, indirect branches, opaque
fragments and branch-target validation require coverage too. The existing
finalizer also collects rewrite candidates in its native-word walk, so simply
handing it these records would not eliminate that walk. The shared host lock
covered build and capture. Hash-checked per-contract data are in
`/tmp/wago-branch-target-census-163.jsonl` while available.

A follow-up classified the 758 branches without wrapper records: 677
conditional branches, 49 compare-and-branch instructions, and 32 direct
calls. No unconditional or test-bit branches were missing in this sample.
The same instrumentation and exclusions apply; it does not determine the
source of each missing record or imply that these counts generalize to other
modules or configurations. Raw classified data are
`/tmp/wago-branch-target-census-classes-163.jsonl` while available.

Recording calls to the encoder's `PatchBranch19` and `PatchBranch26` methods
instead covered 3,886 of the same 3,924 in-range branches, again with no
recorded target mismatches. Of 172 branch-bearing invocations, 158 were fully
covered. The 38 uncovered branches comprised 32 direct calls and six
conditional branches. The diagnostic clears its map at the existing encoder
reuse reset, but speculative patches, later code rewrites, additional entries,
other branch forms and opaque functions still need explicit treatment before
such an inventory could become authoritative. Tracking a map here is only
instrumentation; its allocation and execution costs are not measured and it
is not a proposed production representation. Raw output is
`/tmp/wago-branch-target-census-encoder-classes-163.jsonl` while available.

## Single-byte signed-33 reader screen (discarded)

An overlay added a single-byte signed-33 path to both Wasm readers. Wasm,
ARM64 backend and public runtime suites passed, including differential checks
over every possible first byte, malformed and truncated encodings, values,
errors and cursor positions. Thirty alternating fresh-process pairs for each
of the 163 local contracts on Go 1.27.1 Darwin ARM64 with `GOMAXPROCS=1` and
one worker gave candidate/current geometric ratios of 1.0051 compile and
1.0030 peak RSS; native byte counts matched. The shared lock covered tests and
capture, and the host was not isolated. Exact native images, guest timing,
metadata, TinyGo and all feature profiles were not qualified. This screen did
not demonstrate a benefit, so the overlay was discarded. Samples and summary
are `/tmp/wago-s33-fast-path-163.jsonl` and
`/tmp/wago-s33-fast-path-163-summary.json` while available.

