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
