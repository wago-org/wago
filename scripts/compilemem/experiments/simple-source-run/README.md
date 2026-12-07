# Source-order local and constant run experiment

This overlay extends the existing immediate-free integer run with `local.get`,
`i32.const`, and `i64.const`, invoking the same source-order lowering for each
instruction. It returns to the ordinary driver for profiling, register checks,
pending stack rewinds, store forwarding, select grouping, streaming reductions,
and other exceptional state. It is a prototype, not a production fast path.

The ARM64 backend and public runtime suites passed. The register-check build
also passed, but explicitly uses the ordinary driver and therefore does not
qualify the new path under register checking. In 15 alternating fresh-process
pairs per workload over the 173 locally reconstructed IDs, standard Go 1.27.1
on Darwin ARM64 with one worker and `GOMAXPROCS=1` gave a candidate/control
compile geometric mean ratio of 1.0097 and mean peak RSS ratio of 1.0079.
Native image sizes matched, but exact bytes, metadata, execution performance,
TinyGo and other feature profiles were not qualified. Host interference and
binary layout can affect the small measured differences. The local artifacts
are hash-verified reconstructions, not a verified historical wasm.fyi bundle.
Raw samples are `/tmp/wago-simple-source-run-173.jsonl` while available.

This implementation was discarded: the screen did not show a benefit and
does not justify additional production complexity.
