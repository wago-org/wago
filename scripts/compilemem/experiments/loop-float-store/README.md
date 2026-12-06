# Floating-store loop fact screen

This discarded ARM64 overlay adds a floating-store bit to the existing
loop-recipe facts. A completed local-write lookahead with no `f32.store` or
`f64.store` rejects the floating-map prefix; the existing prefix requires one
of those stores to succeed. Incomplete lookaheads retain the old path. The
integer-map recognizer and its work budget remain unchanged. This was a
prototype, not a complete proof for all configurations.

An instrumented comparison over 173 locally reconstructed workload IDs saw
2,892 floating-map prefix calls in the control and 1,440 in the candidate,
with fewer calls in 33 workloads. Instrumentation changes the binaries; counts
are not timing or unique-loop counts. The ARM64 backend and public runtime
suites passed with the overlay.

On Darwin ARM64 with standard Go 1.27.1, `GOMAXPROCS=1`, one worker and
alternating fresh-process pairs, candidate/control geometric ratios were:

| Pairs per workload | Compile | Peak RSS |
| --- | ---: | ---: |
| 15 | 0.99752 | 1.00252 |
| 30 | 0.99964 | 1.00223 |

The control was production source `ad8e51742`, not main. Native image sizes
matched in every pair; exact images, metadata, other feature profiles, TinyGo
and execution were not independently qualified. The VM and other processes
were active, so small differences are noisy. Despite fewer prefix calls, this
particular extra handoff did not improve the cohort and was not retained.
The local artifact hashes are verified but cannot prove identity with the
historical report's missing artifact bundle.

Raw timing captures and summaries are `/tmp/wago-loop-float{,-repeat}-173.jsonl`
and corresponding `-summary.json` files; the instrumented census is
`/tmp/wago-float-prefix-173.json`, while available. To regenerate the overlay
from this checkout:

```sh
python3 scripts/compilemem/experiments/loop-float-store/generate.py
go test -overlay /tmp/wago-loop-float-overlay.json ./src/core/compiler/backend/railshot/arm64 ./src/wago
```

The generator uses asserted source substitutions and writes under `/tmp`.
Coordinate intensive builds, tests and measurements with the shared host lock
in `/Users/work/LOCK.md`.
