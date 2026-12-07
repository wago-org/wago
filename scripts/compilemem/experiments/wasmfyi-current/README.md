# Exact wasm.fyi MVP snapshot

This directory records the local wasm.fyi `corpora/manifest.json` generated at
2026-12-07T02:38:44.471Z, SHA-256
`8ce77137a33efb8c001bbe140d3794218fa18d9874738b6571155a933f013a44`.
It names 163 core MVP contracts and their exact result oracles and artifact
hashes. The source manifest and binaries were untracked in the local wasm.fyi
checkout at preparation time; this is a recorded local snapshot, not a claim
about any published revision. Sixty artifact hashes are absent from the
older 173-ID reconstructed set. This set must be reported separately.

`materialize.py` requires the source manifest to match the recorded bytes,
checks every artifact's path, length and hash, and writes a compile manifest
and wasmbench workload set. It retains the exact export, arguments and result
oracle. All contracts are run with a fresh instance per sample; this makes no
claim that a contract is safe for batched steady-state measurement.

```sh
python3 scripts/compilemem/experiments/wasmfyi-current/materialize.py \
  /path/to/wasm.fyi/corpora /tmp/wago-wasmfyi-current-163
python3 scripts/compilemem/experiments/wasmfyi-current/adapter-overlay.py \
  /path/to/wasmbench/adapters/wago /tmp/wago-wasmfyi-overlay
```

The adapter overlay combines the one-instance first-call measurement with the
corpus's `env.host_add` import. The callback has the same typed `i32 + i32`
implementation used by the wasm.fyi Wago adapter. The custom `identity-v1`
profile activates its import set; the additional identity import is unused by
this corpus. Build both main and candidate adapters from the same harness and
overlay, with only their Wago module replacement changed.

Run compile-only comparisons with `compare-darwin.py` and the generated
`manifest.json`. Run single-instance wall comparisons with
`experiments/batched-execution/runner.py` using `--scenario first-call
--samples 1`, followed by `verify-oracles.py` here and
`experiments/batched-execution/summarize-process-wall.py`. Process wall time
includes startup, protocol, input handling, compilation, instantiation, first
call, verification and teardown. It is distinct from compile-only time and RSS.
Use the shared host lock for builds, tests and timing captures, and preserve
power and process audits.

## Compile-only comparison

The identical public compile caller was built with standard Go 1.27.1 for
Darwin ARM64, `GOMAXPROCS=1` and one function worker. Exact Wago main
`266b67c7b947b363c04802c3500a10646dd22984` and branch production code at
`b1c460889` were compared across all 163 recorded contracts in 30 alternating
fresh-process pairs per contract. Later branch changes through `535dddbb5`
are tests or benchmark documentation and do not alter production code.

The branch/main geometric and arithmetic means of workload-median compile
ratios were 0.8852 and 0.8858. Mean workload-median compile times were
211.7 µs on main and 188.4 µs on the branch. Mean workload-median peak RSS
was 6.845 MiB on main and 6.381 MiB on the branch; the geometric RSS ratio
was 0.9321. Native code sizes matched. The process-wall geometric ratio was
1.0000; this separate metric includes process startup and is not compile
latency. These are compile-only process peaks, not instantiation or guest RSS.

The host was not isolated from other activity, and this local untracked corpus
snapshot is not a claim about a published wasm.fyi revision. Code size parity
is not image-byte, metadata, oracle or execution parity. Captures and host
audit are `/tmp/wago-wasmfyi-current-compile-163.jsonl`,
`/tmp/wago-wasmfyi-current-compile-163-summary.json`, and
`/tmp/wago-wasmfyi-current-compile-audit.txt` while available. The shared
host lock covered the timing batch.

## Oracle and lifecycle checks

The wasmbench adapter variant passed all 163 exact result oracles for both
main and branch. A separate image comparison found no mismatches across all
326 default- and explicit-bounds native images. These checks do not establish
metadata or execution-time parity.

Twelve fresh-process pairs per contract using that single-instance adapter
also passed all oracles. Whole-process wall ratios were 0.9966 geometric and
0.9969 arithmetic; mean workload-median walls were 6.294 ms on main and
6.260 ms on the branch. This includes startup and harness overhead, so it is
not the wasm.fyi CLI's own end-to-end timing. Machine activity and 12-pair
sampling limit precision. Receipts, image comparison, and summary are
`/tmp/wago-wasmfyi-current-oracles-163/`,
`/tmp/wago-wasmfyi-current-image-parity.json`,
`/tmp/wago-wasmfyi-current-e2e-163/`, and
`/tmp/wago-wasmfyi-current-e2e-163-summary.json` while available.

`official-e2e.py` compares two builds of the unmodified wasm.fyi Wago adapter
using its native JSON protocol and one fresh process per role and pair. It
starts its timer after process creation, then sends compile, instantiate and
one-call requests and checks the exact result before stopping the timer. This
follows the wasm.fyi CLI's one-sample lifecycle boundary, including adapter
startup that continues after process creation, input reading, protocol
roundtrips and verification. It is not compile-only time or RSS. Build the
same adapter source with separate Wago module replacements; use the shared
host lock to build and run. `summarize-official-e2e.py` checks corpus identity,
all expected results and complete role/pair receipts before computing median
paired workload ratios. Run `python3 test_tools.py` for synthetic success and
corruption checks of the benchmark tools.

For multiple execution samples, pass `--samples N`. The runner records all
adapter sample durations and checks the final result, matching the wasm.fyi
adapter protocol. Its lifecycle estimate subtracts later sample durations and
is clamped to at least compile + instantiate + first-call duration, as in the
CLI. The summarizer reports the median of later samples as a steady diagnostic;
it withholds aggregate steady ratios if any workload contains a zero-duration
sample. These short samples can still be noisy, and checking the final result
is not equivalent to verifying every intermediate invocation.

In that compile capture, the largest candidate workload-median peak RSS was
6.922 MiB (`realworld/protobuf-wire-codec`), and none of the 163 workload
medians exceeded 7 MiB. This does not bound individual launches or other
workloads; the user-set threshold is a mean peak-RSS target.

## Static opcode census

`opcode-census.py <materialized-manifest>` verifies artifact hashes and counts
MVP instructions and adjacent opcode pairs and triples within function bodies.
It is a corpus diagnostic, not a validator, dynamic execution count, or timing
measurement. It counted 477 functions and 72,965 instructions in this snapshot;
`local.get; i32.const; i32.add` was the most frequent triple, with 4,025 static
occurrences. Immediate widths and optimization eligibility are not counted, so
this does not predict the coverage or benefit of any specialized lowering.
Of those 4,025 triples, 2,447 use a one-byte encoded constant. This static
count does not account for runtime compiler-state gates or repeated compilation.
The one-byte form appears in 160 of the 163 static artifacts; this still does
not establish whether the compiler-state guards admit those occurrences.
The same static scan found 129 functions containing a memory instruction
inside a loop, with 708 total loop headers in those functions. This is an
upper-shape census for loop-recipe work, not a count of eligible or executed
recipes; it includes nested headers and memory-size/grow operations.
