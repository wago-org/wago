# Pre-compile RSS with the compiler retained

This diagnostic compares fresh processes before and after the public compile
call while keeping that call reachable in both binaries. The probe reads the
artifact and constructs the ordinary one-worker configuration in either mode.
With `WAGO_MEASURE_FLOOR=1`, it returns immediately before compiling; otherwise
it compiles and reports native image size. The pre-compile duration printed by
this probe is only the time taken to check the environment and keep values
alive, **not compile latency**. The full-compile duration includes the same
environment check, so use the dedicated compile probe for the main comparison.

The same source was built using standard Go 1.27.1 on Darwin ARM64, once at
main `266b67c7b947b363c04802c3500a10646dd22984` and once at branch
`d2b76a090`, with `GOMAXPROCS=1`. For 173 locally reconstructed IDs, 30
alternating fresh-process pairs per ID in pre-compile mode measured mean
workload-median peak RSS of 5,549,535 bytes on main and 5,560,332 bytes on the
branch, a branch/main geometric ratio of 1.00195. In a separate capture with
the same binaries and 15 pairs per ID in compile mode, those means were
7,292,679 and 6,797,750 bytes respectively, a geometric ratio of 0.93184.
Native image sizes matched. These are independent process high-water marks,
not a breakdown of physical memory; do not subtract them as an attribution.
They indicate that the observed difference in this particular caller appears
after the pre-compile boundary, but cannot identify whether code residency,
heap, mappings or other behavior cause it. The pre-compile footprint itself
already exceeds 31% below this main compile mean, so reducing scratch alone in
this caller cannot reach that target without also changing its earlier
footprint. A different caller or executable layout can have a different floor.

The host was on AC power, with a VM and desktop workloads active. Input hashes
match the local manifest, but the reconstructed inputs are not proven identical
to the historical Slipstream report's sealed artifacts. Both binaries were
built under the shared host lock; each capture held the lock separately. Raw
samples are `/tmp/wago-retained-floor-173.jsonl` and
`/tmp/wago-retained-compile-173.jsonl`; host audits are
`/tmp/wago-retained-floor-audit.txt` and `/tmp/wago-retained-compile-audit.txt`.

To reproduce, build `probe.go.txt` as a Go source file from each revision,
then use `scripts/compilemem/compare-darwin.py` with the same manifest and
`WAGO_MEASURE_FLOOR=1` for the pre-compile capture. Omit the variable for the
full-compile capture. Use the machine's shared host lock for builds and
measurements.

## Optimization snapshot ablation

A non-production overlay made `initializeOptimizationDefaults` a no-op and ran
only the pre-compile mode. This intentionally breaks config snapshot semantics
and must not be used for compilation. Against the branch floor binary above,
15 alternating fresh-process pairs per ID measured mean workload-median peaks
of 5,560,142 bytes normally and 5,473,961 bytes with the snapshot skipped
(geometric ratio 0.98450). This roughly 84 KiB difference does not include
the snapshot work that a real implementation would need before compilation.
The changed executable layout and host activity affect the result, so it is
not a strict bound on every possible implementation. It does not support
prioritizing a semantic change to the optimization snapshot as a route to the
remaining RSS goal. The shared host lock covered the build and measurement;
the overlay, samples and audit are `/tmp/wago-floor-no-defaults.json`,
`/tmp/wago-floor-no-defaults.go`, `/tmp/wago-floor-no-defaults-173.jsonl`,
and `/tmp/wago-floor-no-defaults-audit.txt`.

## Backend flag initialization ablation

A second diagnostic overlay replaced 136 simple ARM64 backend package-variable
environment comparisons with their default boolean values in 74 files. It
intentionally ignores nondefault settings and is not a production change. In
15 alternating pre-compile fresh-process pairs per reconstructed workload,
the normal and ablated mean workload-median peaks were 5,558,438 and
5,575,390 bytes respectively (geometric ratio 1.00305). The same retained
compiler driver was used, but the overlay changes executable layout, so this
is not a strict bound on possible startup refactors. It provides no evidence
that eliminating these reads would deliver the required RSS reduction.

The host was on AC with other processes active. The shared lock covered build
and capture. The temporary overlay and raw samples are
`/tmp/wago-env-constant-overlay.json` and
`/tmp/wago-env-constant-floor-173.jsonl`; the host audit is
`/tmp/wago-env-constant-floor-audit.txt`.

## Serial-only linker ablation

A non-production overlay forced serial ARM64 backend compilation, hint
scanning and Wasm function validation. The resulting binary no longer exposed
`compileModuleParallel`, `scanModuleHintsParallel`, or
`validateFunctionsParallel` symbols in `go tool nm`. It does not implement
requested parallel worker behavior and is not a production candidate.

Fifteen alternating fresh-process pairs per reconstructed workload compared
the same retained-compiler driver with and without the overlay. Mean
workload-median pre-compile RSS was 5,559,195 and 5,575,958 bytes respectively
(geometric ratio 1.0030). A separate full-compile capture measured geometric
candidate/control ratios of 0.9951 for compile time and 1.0025 for peak RSS;
native sizes matched. Changed executable layout and host activity limit
precision. These results do not show a large serial-caller benefit from
removing the three paths, and do not measure parallel workloads, complete
metadata, native byte equality or execution. Each capture held the shared host
lock independently. Overlay, samples and audits are
`/tmp/wago-no-parallel-overlay.json`,
`/tmp/wago-no-parallel-{floor,compile}-173.jsonl`, and
`/tmp/wago-no-parallel-{floor,compile}-audit.txt`.
