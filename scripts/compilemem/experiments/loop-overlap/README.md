# Loop-lookahead overlap census

This diagnostic instruments the existing ARM64 `scanLoopSetLocals` calls; it
does not implement or change a compiler optimization. It records completed
source ranges and groups them by compilation attempt, function index, inline
depth, local base and trace PC base. The union of ranges in each group is
subtracted from the sum of their lengths. Inline source identities and unusual
re-entries are not independently proven unique by that grouping, so overlap
can be overstated. Incomplete scans are counted but excluded from byte totals.

On 173 reconstructed local workload IDs, one public compile per workload,
Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, the census found 2,016
scans, 2,015 completed scans and 1,467 completed scans with a scoped-constant
collector. Completed scans visited 547,286 source bytes, of which 281,080 were
in the per-group range unions: **266,206 visits overlapped**. Overlap appeared
in 54 workloads. The largest was yyjson (155,773 overlapping visits out of
228,975), followed by PCRE2 (18,334/44,053) and nanosvg (12,838/35,199).
Counts are byte visits rather than time or unique instructions. The probe logs
on each scan and changes the compiler binary; it is not a benchmark. The input
hashes are verified, but the artifacts are not proven to be the historical
report's exact bundle. The raw receipt, including binary and manifest hashes,
is `/tmp/wago-loop-overlap-173.json` while available.

This identifies a potential ceiling for reusing source traversal, not a safe
cache or expected performance gain. In particular, reuse must account for the
selected constant slots, backend-specific call-preservation decisions, wide
local indexes, inline source identity and local base, failed scans, the wide
probe's 512-byte and 4,096-work-unit limits, and the exact order of output
locals. Existing summaries and prior failed handoff experiments are documented
in `../loop-summary/README.md` and
`docs/compiler-refactor-cohort-2026-12-05.md` under “Loop lookahead census”.
Those earlier results show that collecting summaries can cost more than the
rescans it removes. A useful next prototype should collect nested results while
an already-required outer scan is running, charge bounded sidecars to scratch,
and compare each substituted result with an independent scan before timing it.

To reproduce from the repository root, with the materialized manifest from
`../reconstructed-173/README.md`:

```sh
python3 scripts/compilemem/experiments/loop-overlap/generate.py
cp scripts/compilemem/experiments/loop-summary/single-loop-caller.go.txt /tmp/wago-loop-overlap-caller.go
go build -overlay /tmp/wago-loop-overlap-overlay.json -o /tmp/wago-loop-overlap-probe /tmp/wago-loop-overlap-caller.go
python3 scripts/compilemem/experiments/loop-overlap/census.py /tmp/wago-reconstructed-materialized/manifest.json /tmp/wago-loop-overlap-probe /tmp/new-loop-overlap.json
```

The generator uses asserted substitutions against the current source; inspect
it if the source changes. It writes only to `/tmp`. Coordinate intensive builds
and captures with the shared host lock in `/Users/work/LOCK.md`.
