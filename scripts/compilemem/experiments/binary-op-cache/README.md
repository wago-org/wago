# Binary lowering opcode cache

This overlay reads a deferred binary node's operation once on entry to
`condenseBinary` and reuses it throughout the existing selection and emission
path. It does not change the selected recipes. The proposal assumes recursive
lowering and failed recognizers do not mutate the parent node's operation; that
invariant was not separately proved or instrumented.

ARM64 backend and public runtime suites passed with the overlay. Fifteen
alternating fresh-process pairs per workload across 173 reconstructed IDs,
standard Go 1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave a
candidate/control geometric compile ratio of 0.9953 and mean peak RSS ratio
of 1.0023. Arithmetic means of workload-median compile times were 453.2 versus
452.5 microseconds. Native image sizes matched; exact bytes, metadata,
execution and other feature profiles were not qualified. A heavily active VM
and desktop processes make the small timing movement uncertain. The local
artifact hashes do not establish identity with the historical report bundle.
The overlay was not retained. Raw samples and host audit are
`/tmp/wago-binary-op-cache-173.jsonl` and `/tmp/wago-binary-op-cache-audit.txt`
while available; the shared host lock covered build, tests and capture.
