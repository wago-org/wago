# Nested loop scan cache experiment

This is an experimental overlay, not production compiler code. When an existing
loop lookahead sees nested loops, it builds bounded local-write and selected
constant summaries for them, then tries those summaries at later loop entries.
It falls back for calls, wide locals, unsupported classified operations,
excessive nesting or capacity, inlined contexts, and constant scans with a
work budget. It accepts a cached constant result only when the outer scan had
access to the same function-level selected constants. Source offsets, function
scratch and the retained sidecar need further lifetime and identity analysis
before production use. In particular, this experiment has not qualified all
proposals, malformed input, nondefault policies, metadata, concurrent workers,
TinyGo or giant bodies.

The default generated overlay performs an independent original scan on every
cache hit and compares the local list, call result, constant mask, blocked bit
and call-preservation state. An initial fixed-scratch prototype passed the
ARM64 backend and public runtime suites. Across 173 hash-verified reconstructed
workload IDs it produced **677 matching hits in 51 workloads**. A compacted
version produced the same counts. The final generator uses compact records,
lazy heap allocation and an experimental admission gate for functions with at
least 1,024 body bytes and at most 64 locals; its shadow comparison found
**609 matching hits in 45 workloads**. This gate reuses an existing body-size
flag only for the experiment, not as a proposed production interface. A
corpus differential is not a proof for arbitrary inputs.

With shadow rescans removed, Go 1.27.1 on Darwin ARM64, `GOMAXPROCS=1`, one
worker and 15 alternating fresh-process pairs per reconstructed workload gave:

| Overlay version | Candidate/control compile geometric ratio | Peak RSS geometric ratio |
| --- | ---: | ---: |
| Initial fixed scratch | 1.01491 | 1.00828 |
| Compact fixed scratch | 1.00896 | 1.00394 |
| Compact, lazy and size-gated | 1.00824 | 1.00278 |

The control was production commit `2418ab6e5`, not main. Native image sizes
matched in every pair. In the final screen, the 45 workloads with separately
observed hits had a 1.0111 compile geometric ratio; yyjson had 82 hits and a
1.0540 ratio. Hit counts are from a different, instrumented build and cannot
attribute timings. Native image bytes, full feature profiles and execution were
not compared for these variants. The host was on AC and a VM and other processes
were active. These screens did not support retaining this design. In
particular, the earlier byte-overlap census is not an estimate of saved time.

Raw captures and summaries are `/tmp/wago-nested-fast-173.jsonl`,
`/tmp/wago-nested-compact-fast-173.jsonl`,
`/tmp/wago-nested-gated-fast-173.jsonl` and their matching `-summary.json`
files. Shadow receipts are `/tmp/wago-nested{,-compact,-gated}-diff-173.json`.
The reconstructed inputs are verified against local hashes, but their identity
with the historical report's artifacts is unproven. Only the final gated
variant is reproducible from the current generator; the first two were earlier
prototype revisions.

From the repository root, after materializing the reconstructed manifest:

```sh
python3 scripts/compilemem/experiments/nested-loop-cache/generate.py
go test -overlay /tmp/wago-nested-overlay.json ./src/core/compiler/backend/railshot/arm64 ./src/wago
cp scripts/compilemem/experiments/loop-summary/single-loop-caller.go.txt /tmp/wago-nested-caller.go
go build -overlay /tmp/wago-nested-overlay.json -o /tmp/wago-nested-diff /tmp/wago-nested-caller.go
python3 scripts/compilemem/experiments/nested-loop-cache/census.py /tmp/wago-reconstructed-materialized/manifest.json /tmp/wago-nested-diff /tmp/new-nested-diff.json
python3 scripts/compilemem/experiments/nested-loop-cache/generate.py --fast
go build -overlay /tmp/wago-nested-overlay.json -o /tmp/wago-nested-fast /tmp/wago-nested-caller.go
```

The generator uses asserted source substitutions and writes under `/tmp`.
`--fast` removes the differential checks and is solely for a timing screen.
Coordinate intensive builds, tests and timing with the shared host lock in
`/Users/work/LOCK.md`.
