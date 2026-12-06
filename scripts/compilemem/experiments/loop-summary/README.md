# Bounded loop-summary experiment

This is an isolated prototype, not part of Wago's compilation path. A builder
records local writes, candidate constants, call descriptors and barriers for
nested loops. It bounds nesting, loops, candidates and calls; unsupported
operations and overflow invalidate affected summaries so a consumer can fall
back to the current scan. Storage is reusable and its retained capacity is
capped. The builder does not itself validate instructions or resolve backend
call-preservation decisions.

`coverage.patch` is an instrumented overlay for the existing ARM64 hint walk.
It reparses some immediates and applies a deliberately conservative opcode
allowlist. It is a coverage probe, not a proposed production handoff and not a
Wasm effect descriptor. A fresh-process census of 148 hash-verified wasm.fyi
artifacts recorded 2,108 loops across 142 artifacts, 1,914 marked complete,
1,938 constant entries and 714 call entries. Counts include nested loops and
are not proof that summaries reproduce the backend's decisions. Instrumented
results and temporary overlay are `/tmp/wago-loop-summary-census-148.json` and
`/tmp/wago-loop-summary-overlay.json`.

A follow-up `parity.patch` records loop-body offsets and compares each complete
summary with `scanLoopSetLocals`. Across the same 148 artifacts, all 1,914
complete summaries matched the original local-write mask and call presence;
1,451 with selected function constants also matched the original scoped
constant mask. This check uses a copy of the scanner to finish constant
selection and does not resolve actual call-preservation decisions. It does not
cover incomplete summaries, malformed modules, native images, metadata, or
execution. The diagnostic explicitly performs the original scans and therefore
cannot measure a speedup. Raw output and overlay are
`/tmp/wago-loop-summary-const-compare-148.json` and
`/tmp/wago-loop-summary-compare-overlay.json`.

A separate 15-pair fresh-process public-compile screen compared the coverage
collector (without the parity rescans) with production on the same 148
artifacts. Candidate/control geometric ratios were 1.0124 for compile time
and 0.9976 for peak RSS; native byte counts matched. The collector is not
consumed and all original lookahead scans still run, so this measures added
work rather than the net effect of replacing those scans. The RSS movement
and small timing changes are subject to binary layout and host activity. The
raw samples are `/tmp/wago-loop-summary-collect-148.jsonl`.

`consumer.patch` is a subsequent end-to-end experiment. It compacts complete,
call-free summaries into a bounded module sidecar and substitutes them at loop
entry, falling back for calls, wide probes, incomplete summaries and inlining.
A diagnostic census recorded 948 substitutions in 35 artifacts. All 148 native
image hashes and lengths matched the original compiler. A 15-pair public-path
screen measured candidate/control geometric ratios of 1.0153 for compile and
1.0000 for RSS, so this version does not demonstrate a gain. Raw results are
`/tmp/wago-summary-use-{148.jsonl,hash-148.json,census-148.json}`. The measured
version preceded a guard added for tree-backed functions; it is not a
measurement of the exact final patch.

With that guard, public runtime tests passed, but two ARM64 backend tests failed:
the serial hint path populates the new sidecar while the parallel hint path does
not, so the tests correctly detect differing sidecars. This experimental patch
is incomplete and must not be used in production. It also needs correct
scratch accounting, bounded sidecar growth, malformed-input and overflow tests,
call-preservation support and full metadata and execution qualification.

A validation-gated variant passes the already validated function facts to the
backend and collects summaries only for functions with loops and possible
calls or relevant helpers. It kept the same 948 observed substitutions in 35
artifacts. ARM64 backend and public runtime suites passed, including the
serial/parallel sidecar tests; all 148 native image hashes and lengths matched.
A 15-pair public-compile screen measured geometric candidate/control ratios
of 1.0004 compile and 0.9960 peak RSS. Within that same capture, the 35
workloads with recorded substitutions measured 1.0066 compile and 1.0007 RSS;
the other 113 measured 0.9985 and 0.9946. The activation census was collected
with a separate instrumented build. Those small differences are noisy and
are not evidence of the requested gain. The overlay remains experimental: its
sidecar capacity is not charged to scratch statistics, calls and unsupported
cases fall back, source identity and option coverage need more tests, and
metadata, first-call, steady execution and TinyGo are unqualified. The saved
patch is `gated-consumer.patch`; raw samples, hashes and activation census are
`/tmp/wago-summary-gated-148.jsonl`, `/tmp/wago-summary-gated-hash-148.json`,
and `/tmp/wago-summary-gated-census-148.json`.

A follow-up (`reduced-collector.patch`, relative to the gated overlay) avoids
calling the collector for ordinary numeric, memory and control instructions;
a call or unrecognized instruction invalidates the active summaries instead
of retaining call descriptors. In a 15-pair public-compile screen, geometric
candidate/control ratios were 1.0002 compile and 0.9978 RSS overall, and 1.0001
compile and 1.0016 RSS for the 35 previously active workloads. A separate
instrumented build observed the same 948 substitutions in 35 artifacts; all
148 native image hashes and lengths matched. These small results are noisy and
do not establish a gain. Runtime, full feature paths and execution were not
requalified. Raw samples and parity/census are
`/tmp/wago-summary-fast-148.jsonl` and
`/tmp/wago-summary-fast-parity-148.json`.

Before this can replace any scan, broaden comparison with
`scanLoopSetLocals` to include barriers, all call forms,
inline local bases, nested scopes, work limits, wide locals and incomplete or
invalid input. Then measure full scratch including capacity, native bytes and
metadata, compile time, fresh-process peak RSS and execution. Collection may
cost more than it saves; the current experiment has no performance evidence.

Run the builder checks with:

```sh
go test ./scripts/compilemem/experiments/loop-summary
```

The patch is relative to the source at commit `2b508226a`. Apply it only to an
isolated copy or build overlay, never directly to production. Coordinate builds
and timing-sensitive measurements with the shared host lock.

## Reuse decoded immediates

`decoded-collector.patch` is relative to the gated plus reduced-collector
prototype above. It passes the already decoded local index and integer constant
from the hint scanner to the summary builder instead of reading those
immediates a second time. The same conservative call and unsupported-opcode
fallbacks remain; this is still an experimental sidecar, not production code.
The temporary overlay also contains the earlier prototype's unqualified
capacity and configuration limitations.

ARM64 backend and public runtime tests passed with the overlay. Fifteen
alternating fresh-process pairs for each of the 173 reconstructed workload IDs,
Go 1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave candidate/current
geometric ratios of **1.0123 compile** and **1.0000 peak RSS**. Native byte
counts matched; exact bytes, metadata, execution, TinyGo and arbitrary inputs
were not qualified. The host was not isolated from unrelated work, so the
small measured difference is noisy. Eliminating the repeated immediate decode
by itself does not establish that this handoff saves compile time. The local
artifacts are hash-verified but are not proven identical to the historical
Slipstream report. Build, tests and capture used the shared host lock.

Generator, overlay, samples and summary are `/tmp/wago-loop-handoff-decoded.py`,
`/tmp/wago-loop-handoff-decoded-overlay.json`,
`/tmp/wago-loop-handoff-decoded-173.jsonl` and
`/tmp/wago-loop-handoff-decoded-173-summary.json`.

## Compact conservative summary

`compact/summary.go` is an alternate builder for the decoded-collector
prototype. Its common record is 16 bytes: a 64-bit local-write mask, a source
offset and a 31-bit constant fingerprint plus an invalidation bit. It supports
at most eight nested active loops and 64 recorded loops. A wide local,
unsupported instruction, call or nesting overflow invalidates affected loops;
the established scan remains the fallback. The fingerprint can report a false
match: `compact-consumer.go.txt` falls back when a selected function constant
might occur, rather than changing its register-pinning decision. Builder tests
cover record size, nested propagation, negative constants and invalidation.
This is not a complete production effect or liveness summary.

For the screen, the compact builder replaced `summary.go` via a Go overlay,
`compact-consumer.go.txt` replaced the prior experimental consumer, and the
decoded-collector overlay above supplied the remaining experimental wiring.
The ARM64 backend and public runtime suites passed; this does not qualify all
fallback, sidecar-accounting, build-profile or concurrency cases.

Fifteen alternating fresh-process pairs per reconstructed workload, standard
Go 1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, measured
candidate/current geometric ratios of **1.0067 compile** and **1.0072 peak
RSS**. Native byte counts matched. Exact native bytes, metadata and execution
were not separately checked. This result did not justify production adoption;
small differences are affected by binary layout and host activity. The local
artifacts are hash-verified but not proven identical to the historical report.
Builds, tests and capture used the shared host lock. Raw output, summary and
experimental overlay are `/tmp/wago-loop-compact-173.jsonl`,
`/tmp/wago-loop-compact-173-summary.json` and
`/tmp/wago-loop-compact-overlay.json`.
