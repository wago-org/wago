# Startup flag presence screen

This overlay replaces 136 simple ARM64 package-variable comparisons against
`WAGO_` environment values with a shared helper. A package initializer scans
the environment once; when no `WAGO_` entry exists, comparisons against `0`
or `1` return false without looking up each name. When one is present, the
helper retains the individual lookup. It is a prototype: nondefault override
combinations, initialization ordering under concurrent environment mutation,
TinyGo and all build configurations were not qualified.

The ARM64 backend and public runtime suites passed in the default environment.
Fifteen alternating fresh-process pairs per workload across 173 reconstructed
local IDs, standard Go 1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`,
gave candidate/control geometric compile ratio 1.0078 and mean peak RSS ratio
1.0068. Compile timing begins after startup; the RSS covers the fresh process.
Native image sizes matched, but exact bytes, metadata and execution were not
checked. Host activity and binary layout affect the result, and local hashes
do not establish identity with the historical report bundle. The overlay was
not adopted. Raw samples and audit are `/tmp/wago-startup-flags-173.jsonl` and
`/tmp/wago-startup-flags-audit.txt` while available; the shared host lock
covered builds, tests and capture.
