# Validation-to-hint stream experiment

This non-production overlay is based on commit `29778b1f2`. It connects
validation to the ARM64 backend's existing hint collector, preserving the
existing emitter. It does not implement function-wide SSA or fuse native
emission into validation. The ordinary compiler is unchanged unless the
overlay is built and `WAGO_EXPERIMENT_FUSED_HINTS=1` is set.

The validator sends validated instruction data to a resumable hint scanner.
Common numeric, local and short scalar-memory instructions update compact hint
state inline; other instructions use the event path. The experiment assembles
production-shaped function hints and sidecars, including count-only local event
information, loop constants and global scores. A bounded buffer retains up to
64 call edges until a memory grow makes a grow-call summary necessary; overflow
falls back to existing analysis. Modules or compilation modes outside the
experiment's supported gates use the existing path. The default Darwin ARM64
configuration uses signal-based bounds checks, so grow-call handling matters.

Validation remains authoritative: observer results are provisional until the
whole module validates, and the late-invalid-body test checks the abort signal.
`SetValidatedOffset` trusts the observer and is not a hardened public API.
The experiment is not ready for production: arbitrary invalid inputs,
proposal-specific cases, trap-visible effects, metadata, grow-summary edge
cases, TinyGo and concurrent workers need further verification. A bounds proof
must never erase a memory dependency.

On 148 hash-verified wasm.fyi artifacts, complete packed hints and sidecars
matched the original scanner. An earlier public-path variant matched native
image hashes across the same cohort; the latest short-memory variant matched
native byte counts, but its image hashes and execution have not yet been
qualified. Two synthetic large/local-heavy bodies also matched packed hints.
These checks do not establish general semantic equivalence.

A 15-pair fresh-process screen per artifact on Darwin ARM64 and Go 1.27.1,
`GOMAXPROCS=1`, compared the same experimental binary with the public handoff
switch off and on. The short-memory variant was **1.0136 times as slow**
geometrically in compile time and **1.0060 times** the peak RSS geometrically.
The arithmetic compile ratio was 1.0141. Native byte counts matched. The
sample is a diagnostic, subject to host interference, and compares the switch
within the experimental binary rather than the production branch with main.
Raw samples: `/tmp/wago-fused-shortmem-switch-148.jsonl`. This result is not a
reason to ship the switch. Previous phase-only screens excluded emission and
are not public compile measurements.

A follow-up cached the previous two opcodes and indices in local variables within
the validator scalar run, synchronizing them at observer callbacks. Packed hints
still matched on all 148 artifacts, but a separate same-binary 15-pair screen
measured a 1.0149 geometric compile ratio and a 1.0058 geometric RSS ratio,
with matching native byte counts. Those separate batches do not isolate a
small effect of caching, but neither demonstrates a public-path gain. The
variant was discarded; raw samples are `/tmp/wago-fused-cached-switch-148.jsonl`.

A later variant removed diagnostic event and decoded-immediate counters from
the streamed consumer's hot path. All 148 packed-hint comparisons still
matched. A 15-pair same-binary public-compile screen gave geometric ratios of
1.0147 compile and 1.0059 peak RSS with the handoff enabled; native byte
counts matched. It does not establish a gain or isolate the cost of the
counters from layout and host noise. The variant was discarded; raw samples
are `/tmp/wago-fused-lean-switch-148.jsonl`.

An instrumented public-path census of the lean variant counted 87,205
instruction callbacks across the 148 artifacts: 20,627 were i32 constants,
16,374 ends and 11,001 conditional branches. Counts reflect this prototype's
activation and are not timing attribution. A temporary constant filter skipped
callbacks for short add/sub immediates and selected unsigned divisors that
cannot contribute a register constant, while preserving the multiply-add
case. Packed hints matched across all 148 artifacts. A 15-pair same-binary
public screen measured 1.0133 compile and 1.0058 RSS geometric ratios, with
matching native byte counts. This is still slower with fusion enabled. The
filter duplicates backend-specific admission logic in the validator and is not
production-ready; arbitrary immediates, options, images and execution remain
unqualified. The incremental patch is `constant-filter.patch`; raw census and
samples are `/tmp/wago-stream-opcensus-148.json` and
`/tmp/wago-fused-const-filter-148.jsonl`.

A subsequent direct branch-hint path handled validated `br`, `br_if`, return
and unreachable events without invoking the resumable scanner, retaining local
boundary events and cursor state. In combination with the constant filter it
matched packed hints on all 148 artifacts. A 15-pair same-binary public screen
measured geometric enabled/disabled ratios of 1.0133 compile and 1.0056 peak
RSS; native byte counts matched. This does not demonstrate a gain, and the
incremental prototype remains unqualified for arbitrary modules, images,
metadata and execution. Patch and samples are `branch-fast-path.patch` and
`/tmp/wago-fused-branch-148.jsonl`.

An additional variant updates `br` and `br_if` hints inside the validator's
scalar run, including count-only local boundary events, and delays the control
flag update until the next run boundary. Packed hints matched across all 148
artifacts. A same-binary 15-pair public screen measured enabled/disabled
geometric ratios of 1.0093 compile and 1.0054 peak RSS. A separate direct
comparison against the preceding fused binary measured 1.0044 compile and
0.9953 RSS, so the separate screens do not establish an improvement. Native
byte counts matched, but images, effects at traps, detailed event mode and
execution were not qualified. This experimental change depends on the earlier
constant and branch patches. Its incremental patch and raw samples are
`inline-branch.patch`, `/tmp/wago-fused-inline-branch-148.jsonl`, and
`/tmp/wago-fused-inline-vs-branch-148.jsonl`.

An experimental follow-up moved ordinary void block entry and matching block
end updates into the validator scalar run, sharing bounded parent state and
falling back beyond that bound. All 148 packed-hint comparisons matched. A
15-pair same-binary public screen gave enabled/disabled geometric ratios of
1.0173 compile and 1.0081 peak RSS, with matching native byte counts. The
variant increases coupling between validator and backend state and is not a
production candidate on this evidence; arbitrary nesting, malformed inputs,
metadata, native hashes and execution were not qualified. The incremental
patch and samples are `inline-block.patch` and
`/tmp/wago-fused-inline-block-148.jsonl`.

Recreate the overlay without modifying a checkout:

```sh
python3 scripts/compilemem/experiments/validation-hint-stream/make-overlay.py \
  --root . --out /tmp/wago-stream-overlay
cp scripts/compilemem/experiments/validation-hint-stream/wago-stream-packed-diff-main.go.txt \
  /tmp/wago-stream-overlay/packed-check.go
go build -overlay /tmp/wago-stream-overlay/overlay.json \
  -o /tmp/wago-stream-overlay/packed-check /tmp/wago-stream-overlay/packed-check.go
go test -overlay /tmp/wago-stream-overlay/overlay.json ./src/core/compiler/wasm \
  -run '^TestValidationInstructionObserverLateFailure$' -count=1
```

Run `packed-check` with an artifact path. To screen the public path, build
`./scripts/compilemem/darwin` with the overlay and use
`compare-fusion-switch.py` with that same binary as both baseline and
candidate. The manifest is a JSON array containing `id`, `sha256` and absolute
`artifact` fields. Coordinate intensive builds and timing captures through the
machine's shared host lock. Source changes may make the patch fail to apply;
do not silently retarget it.

A further prototype caches 17 mutable scalar hint fields in local variables
inside the observed validation run and synchronizes them before and after
observer callbacks, rather than dereferencing backend-owned fields for every
fast instruction. It uses the original `prototype.patch`, without the later
incremental branch/block patches. Complete packed hints matched on all 173
reconstructed local workload IDs and the late-invalid-body observer test
passed. In 15 alternating fresh-process pairs per workload with the same
experimental binary, enabling fusion measured 1.0164 times compile time and
1.0054 times peak RSS geometrically; native image sizes matched. Exact image
bytes, execution, malformed-input breadth, and non-default configurations were
not qualified. The host was not isolated from unrelated activity. The local
IDs have verified artifacts but do not establish historical artifact identity.
This is not a production candidate. The incremental patch is
`batched-state.patch`; samples and summary are
`/tmp/wago-batched-cache-173.jsonl` and
`/tmp/wago-batched-cache-173-summary.json`.
