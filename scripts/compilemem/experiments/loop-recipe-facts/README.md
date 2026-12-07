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

A direct follow-up compared the source build of `ad8e51742` with the same
caller built from exact main `266b67c7b947b363c04802c3500a10646dd22984`, using
30 alternating fresh-process pairs per reconstructed workload. Candidate/main
workload-median ratios were 0.88234 geometric and 0.88348 arithmetic for
compile time. Arithmetic means of the workload medians were 450.3 µs on main
and 410.1 µs on the candidate. Mean workload-median peak RSS was 6.951 MiB on
main and 6.465 MiB on the candidate, a 7.0% reduction (geometric ratio
0.92975). Native sizes matched. The source build was made before its commit,
with the same production files, so its Go build metadata describes a dirty
parent checkout. VM and browser activity limit timing precision; this run is
not independent proof that the small handoff caused the change. It does not
measure execution performance or metadata parity. The exact requested compile
and RSS reductions remain unmet. Raw samples and summary are
`/tmp/wago-loop-recipe-source-v-main-173.jsonl` and
`/tmp/wago-loop-recipe-source-v-main-173-summary.json` while available.

The repository-wide `go test ./...` suite subsequently passed on Darwin ARM64
with standard Go 1.25.8, including the TinyGo standalone build matrix. The
shared host lock covered the run. Its full output is
`/tmp/wago-loop-facts-full-go125-tests.log` while available. This is a local
suite result for that toolchain, not a cross-platform or execution-performance
qualification.

## Execution refresh against main

On Darwin ARM64, two wasmbench adapters built with standard Go 1.27.1 used the
same adapter source and harness, with Wago replaced by an archive of exact main
`266b67c7b947b363c04802c3500a10646dd22984` or this branch at `dcb4ec0ab`
(production code unchanged since `ad8e51742`). `GOMAXPROCS=1` and one worker
were used. All 173 reconstructed workload oracles passed in each screen.

Thirty paired fresh-process first calls per workload gave candidate/main
geometric and arithmetic means of the workload median paired ratios of 1.0040
and 1.0042. Five initially slower cases were repeated with 100 pairs; all
exploratory intervals included parity, including QOI encode (1.0255,
[0.9966, 1.0553]). A tiny-add control also included parity. There were no
zero-duration first-call samples.

Five paired steady launches per workload, with three warmups and nine measured
samples each, gave geometric and arithmetic means of the workload mean
per-launch ratios of 1.0242 and 1.0294. This is a noisy initial regression,
not a parity result. The screen had 89 zero-duration measured samples. A
30-launch, 30-sample repeat covered 26 flagged cases and controls; two cases
still had intervals excluding parity. A further 60-launch, 60-sample repeat
produced ratios of 1.0712 [0.9928, 1.2157] for document optimal wrapping and
1.0041 [0.9930, 1.0176] for video deblocking; CoreMark was 0.9996
[0.9956, 1.0033]. All intervals in that repeat included parity. A same-binary
control produced 0.9876 [0.9699, 1.0016] for optimal wrapping and 1.0103
[1.0002, 1.0220] for video deblocking, illustrating measurement variability.
The 26-case repeat had 471 zero-duration samples; the final four-case and
same-binary repeats had none. Ratios and intervals are exploratory, not
corrected for multiple comparisons, and the selected repeats do not replace
the full-cohort average or establish full parity. A VM and other processes were
active throughout.

The full-cohort captures and summaries are
`/tmp/wago-loop-facts-v-main-{first,steady}-173/` and
`/tmp/wago-loop-facts-v-main-first-173-summary.json`; repeat captures are
`/tmp/wago-loop-facts-v-main-{first-outliers,steady-outliers,steady-final}/`
and `/tmp/wago-loop-facts-steady-same-control/`. All original result oracles
and repeat receipts passed; the 173-ID artifacts remain locally reconstructed,
not proven to be the historical sealed bundle. The shared host lock covered
builds and captures. First-call receipts were checked using the repository's
summarizer and full-cohort verifier; subset receipts were independently
checked against the recorded IDs, hashes, successful responses and verified
samples.
