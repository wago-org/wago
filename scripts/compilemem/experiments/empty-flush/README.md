# Empty operand flush

An instrumented one-worker public compile census counted 25,252 empty and
8,035 nonempty operand flushes across the 173 reconstructed workload
appearances. These are counts, not a timing attribution or unique functions.

The overlay fast-paths an empty sentinel while retaining bounds/global
invalidation, scratch-slice length resets, register-owner clearing, pinned
register clearing and the existing rewind decision. Register-check builds
retain the original path. ARM64 backend and public runtime suites passed.

Fifteen and 30 alternating fresh-process pairs per workload on standard Go
1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, gave candidate/control
geometric compile ratios 0.9937 and 0.9966, with mean peak RSS ratios 1.0028
and 1.0024. Native image sizes matched. Exact image bytes, metadata, execution,
all feature profiles and TinyGo were not separately qualified. The host had
an active VM and desktop processes; these small differences are uncertain.
The local hashes do not establish identity with the historical report bundle.
The overlay was not adopted.

Run `census-overlay.py` and `census.py` for the count, or `generate.py` for the
fast-path overlay. Raw evidence is `/tmp/wago-empty-flush-census-173.json`,
`/tmp/wago-empty-flush{,-repeat}-173.jsonl` and matching audit files while
available. The shared host lock covered builds, tests and capture.
