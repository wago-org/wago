# Loop recipe facts handoff

The production ARM64 loop local-write lookahead now also counts `i32.load`
and `i32.store` instructions up to six and two, and records whether it saw
`i32.shr_s`. A completed lookahead can reject the min-plus recipe if it lacks
six loads or two stores, and the signed absolute-difference recipe if it lacks
the shift. These are necessary conditions only: possible matches still use the
existing recognizers. Counts include nested instructions; incomplete scans
and paths that did not perform the lookahead use the original recognizers.
No recipe, bounds proof, or effect ordering is removed.

In an instrumented 173-ID reconstruction, calls reaching the min-plus
inspector went from 2,891 to 1,184 and calls reaching the absolute-difference
inspector from 2,892 to 1,115; 58 workloads had fewer calls. These are counts
from separately built instrumented binaries, not timings or counts of unique
loops. A second instrumentation counted 1,813 and 1,883 source-level gates;
those include calls that would already have failed an earlier eligibility
check and must not be interpreted as removed inspections.

With Go 1.27.1 on Darwin ARM64, one worker, `GOMAXPROCS=1` and alternating
fresh-process pairs per reconstructed workload, comparisons against production
source `2418ab6e5` gave candidate/control geometric ratios:

| Candidate | Pairs | Compile | Peak RSS |
| --- | ---: | ---: | ---: |
| Overlay | 15 | 0.99362 | 0.99551 |
| Overlay repeat | 30 | 0.99615 | 0.99533 |
| Source build | 30 | 0.99696 | 0.99529 |

In the source build, arithmetic mean workload-median compilation was 417.2 µs
for control and 418.4 µs for candidate; mean peak RSS was 6,809,872 and
6,778,004 bytes, respectively. These small changes are susceptible to host
activity and binary layout. The source change is a bounded facts handoff and
not a demonstration of the overall performance target. The source and overlay
both matched the preceding branch's native images in 352 comparisons over the
173 workloads, two local-score stress inputs and one two-giant-function input,
under default and explicit bounds. Exact metadata and full execution timing
were not independently compared. The reconstructed inputs have verified local
hashes, but are not proven identical to the historical report's artifacts.

ARM64 backend and public runtime suites, ARM64 `wago_regalloccheck` tests,
and focused recipe-fact regressions passed. TinyGo 0.41.1 with Go 1.25.8
built the caller and compiled tiny-add. The shared host lock covered builds,
tests and captures; the host was not isolated. Raw captures and summaries are
`/tmp/wago-loop-recipe{,-repeat,-source}-173.jsonl` and corresponding
`-summary.json` files; image receipts are
`/tmp/wago-loop-recipe{,-source}-image-parity.json`. Instrumented census data
are `/tmp/wago-loop-recipe-census-173.json` and
`/tmp/wago-loop-inspect-173.json`, while available.

`generate.py` reproduces the initial overlay against a checkout of the
preceding source, for example a Git archive of `2418ab6e5`, using `--root` to
select it. It writes only under `/tmp`; it should not be applied to the current
source, where the handoff is already present. The census tool consumes a
separately instrumented probe. Use the shared host lock in `/Users/work/LOCK.md`
for intensive builds, tests and captures.
