# ARM64 default-switch specialization diagnostic

`generate.py` creates a temporary Go overlay that folds simple package-level
`WAGO_*` environment comparisons in the ARM64 backend to their values when
those variables are absent. It also supplies static default variables for
existing optimization bindings. This intentionally removes nondefault
settings and is **not a production candidate**. It does not specialize every
switch or change the user's checkout.

On Darwin ARM64, Go 1.27.1, one function worker and `GOMAXPROCS=1`, the same
public compile caller and source `69c53b285` were built with and without the
overlay. No `WAGO_*` variables were present. Fifteen alternating fresh-process
pairs per each of 173 hash-checked reconstructed local workload IDs measured
candidate/control geometric ratios of 1.0154 for compile time and 1.0049 for
peak RSS. The arithmetic mean ratios were 1.0159 and 1.0049. The geometric
process-wall ratio was 0.9994; it includes launcher, startup, input and output.
Native code sizes matched; exact images, execution, nondefault flags and other
build profiles were not checked. The host had active VM and desktop work, and
the inputs are not proven identical to the historical sealed corpus.

The overlay folded 116 declarations across 68 source files. Mach-O `__text`
shrank from 2,845,812 to 2,821,668 bytes (24,144 bytes); total `__TEXT`
shrank by 49,152 bytes. Those file sizes are not resident-memory measurements.
This screen provides no evidence for removing the switches to meet the
performance goals. Raw samples and host audit are
`/tmp/wago-switch-ablation-173.jsonl` and `/tmp/wago-switch-ablation-audit.txt`.
Builds and measurement used the shared host lock.

To reproduce, run `python3 scripts/compilemem/experiments/constant-switches/generate.py`,
use the printed overlay with `go build -overlay ...`, build the same caller
without the overlay, and run `scripts/compilemem/compare-darwin.py` with the
same manifest and environment. Coordinate builds and timing with
`/Users/work/LOCK.md`.
