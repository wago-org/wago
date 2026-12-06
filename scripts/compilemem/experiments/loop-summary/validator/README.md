# Validator-to-loop proof experiment

This is an experimental Go overlay, not a production compiler path. It records
one call-free loop per function only when the byte-backed validator consumes
the complete loop in a single scalar validation run. The proof contains the
loop-body offset and a mask of locals written within that loop. A loop that
leaves the scalar run, writes a local outside the mask, or cannot be represented
falls back. The ARM64 consumer uses a proof only for a non-inlined loop with no
custom instructions and no scoped-constant collector; the existing scanner is
otherwise unchanged. The prototype does not implement function-wide liveness,
register allocation or instruction scheduling.

Generate the overlays from the repository root:

```sh
python3 scripts/compilemem/experiments/loop-summary/validator/generate-collector.py
python3 scripts/compilemem/experiments/loop-summary/validator/generate-consumer.py
python3 scripts/compilemem/experiments/loop-summary/validator/generate-sparse.py
python3 scripts/compilemem/experiments/loop-summary/validator/generate-bounded.py
go test -overlay /tmp/wago-validator-loop-counts-overlay.json \
  ./src/core/compiler/wasm ./src/core/compiler/backend/railshot/arm64 ./src/wago
cp scripts/compilemem/experiments/loop-summary/validator/check.go.txt /tmp/wago-validator-loop-check.go
go run -overlay /tmp/wago-validator-loop-counts-overlay.json /tmp/wago-validator-loop-check.go
```

The generators make asserted text substitutions against the current source;
inspect failures and the generated overlay before reuse. They write temporary
files in `/tmp` and do not modify the compiler. The check covers serial and
parallel validation, a loop that writes two locals, a post-loop-only write, and
a late invalid body. The public runtime suite also includes the separate
live-through-local and post-loop-overwrite execution regression.

The first collector enlarged every `ValidatedFuncFacts` from 8 to 24 bytes and
failed the existing size test. The bounded prototype instead retains the
8-byte common record and stores one 16-byte entry per proved function among
the first 1,024 functions. Per-worker temporary entries are merged in function
order; entries remain provisional until module validation succeeds. A later
version also moved transient proof state out of `funcValidator`, preserving its
existing size invariant. The bounded version passed the Wasm, ARM64 backend
and public runtime suites and the check above. It has not been qualified for
all malformed inputs, overflow, concurrency races, scratch accounting, TinyGo,
other feature profiles, exact native images or execution performance. The
consumer is wired only to the ordinary serial ARM64 public path; other paths
retain the existing scanner. The sidecar's total temporary worker allocation
still needs explicit accounting before production use.

On 173 hash-verified reconstructed workload IDs, a separate instrumented
collector observed 199 proved functions in 86 workloads. An instrumented
consumer matched all 32 substituted scans against the original scanner in 11
workloads. Another census found 95 matching lookaheads in 35 workloads, 63 of
which require scoped-constant facts. A conservative constant-free extension
raised substitutions from 32 to 33; it matched the existing scanner for those
sites but was not timed. These are coverage counts, not performance results.

On standard Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, separate
15-pair fresh-process screens gave candidate/control geometric compile and
RSS ratios of 1.0079 and 0.9959 for collection only, 1.0174 and 1.0057 for
the dense producer/consumer, and 1.0114 and 1.0070 for the bounded version.
Native sizes matched. The host was not isolated and executable layout can
affect the small differences; these are not exact-image or execution proofs.
The bounded handoff is not a performance candidate on this evidence. The
shared host lock covered builds, tests, censuses and captures. Raw files are
`/tmp/wago-validator-loop-{census,consume-census,counts-census,reasons}-173.json`
and `/tmp/wago-validator-loop-{collect,handoff,counts}-173.jsonl`. The local
inputs are reconstructions and are not proven identical to the historical
report's artifacts.

## Scoped-constant fingerprint extension

`generate-bloom.py`, run after the generators above, adds a 31-bit fingerprint
of integer constants seen while validating a proved loop. The consumer can
reuse the local-write proof when none of the selected scoped constants might
match. Fingerprint collisions retain the original lookahead. Unsigned i32
division and remainder force a fallback because their selected register value
can be a transformed reciprocal; wide work-budgeted scans also fall back.
This version grows each sparse proof from 16 to 24 bytes. It does not change the
8-byte always-present function record.

```sh
python3 scripts/compilemem/experiments/loop-summary/validator/generate-bloom.py
go test -overlay /tmp/wago-validator-loop-bloom-overlay.json \
  ./src/core/compiler/wasm ./src/core/compiler/backend/railshot/arm64 ./src/wago
cp scripts/compilemem/experiments/loop-summary/validator/check-bloom.go.txt /tmp/wago-validator-loop-check-bloom.go
go run -overlay /tmp/wago-validator-loop-bloom-overlay.json /tmp/wago-validator-loop-check-bloom.go
```

The suites and targeted check passed. The check covers positive, negative and
multi-byte signed constants, the division fallback, serial/parallel proof
agreement, a post-loop-only write, and late invalid-body rejection. A separate
instrumented run compared each accepted proof with the old scanner: 58 scans
in 17 of 173 reconstructed workloads matched, up from 32 in 11 workloads
without the fingerprint. This does not qualify all encodings, races, malformed
inputs, memory accounting, exact native images or execution performance.

Fifteen alternating fresh-process pairs per reconstructed workload on
standard Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, produced a
candidate/control compile geometric ratio of 1.0246 and RSS ratio of 1.0035;
native byte counts matched. The host was not isolated and executable layout
can affect the result, but the extension did not repay its added cost and is
not retained in production. The shared host lock covered builds, tests,
census and capture. Raw files are `/tmp/wago-validator-loop-bloom-173.jsonl`,
its adjacent summary, and `/tmp/wago-validator-loop-bloom-census-173.json`.

## Gate collection after a validated call

`generate-call-gate.py`, run after `generate-bloom.py`, keeps the original
scalar validator loop for functions until a validated call or helper-capable
boundary has been seen. It uses a specialized collector afterward. A loop
before that boundary simply receives no proof and uses the existing backend
scanner. The consumer and the bounded sparse storage remain experimental.

```sh
python3 scripts/compilemem/experiments/loop-summary/validator/generate-call-gate.py
go test -overlay /tmp/wago-validator-loop-call-gate-overlay.json \
  ./src/core/compiler/wasm ./src/core/compiler/backend/railshot/arm64 ./src/wago
cp scripts/compilemem/experiments/loop-summary/validator/check-call-gate.go.txt /tmp/wago-validator-loop-check-call-gate.go
go run -overlay /tmp/wago-validator-loop-call-gate-overlay.json /tmp/wago-validator-loop-check-call-gate.go
```

The suites and targeted check passed, including the expected no-proof fallback
before a call, proof collection after a call, serial/parallel agreement,
signed constants, the division fallback and a late invalid body. An
instrumented corpus run matched all 60 substituted scans in 18 of the 173
reconstructed workloads against the existing scanner. This is not coverage of
all instructions, feature configurations, exact native images or execution.

In 15 alternating fresh-process pairs per workload on standard Go 1.27.1
Darwin ARM64 with one worker and `GOMAXPROCS=1`, the gated source build had
candidate/control geometric ratios of 1.0222 for compilation and 1.0115 for
RSS. A same-binary on/off version gave 0.9993 and 1.0002, respectively. A
source overlay placing the specialized validator loop in a separate later
file gave 1.0228 and 1.0078 against the original branch. Native byte counts
matched throughout. The source builds did not demonstrate a benefit, while the
same-binary result does not establish that layout alone explains the source
regression. Host activity and executable layout limit these small comparisons.
The shared host lock covered build, test, census and capture; no version is
retained in production.

`generate-call-switch.py` produces the same-binary environment switch and
driver; `generate-call-layout.py` produces the later-file overlay. Raw captures
are `/tmp/wago-validator-loop-call-{gate,switch,layout}-173.jsonl` with
adjacent summaries, and the instrumented census is
`/tmp/wago-validator-loop-call-gate-census-173.json`.
