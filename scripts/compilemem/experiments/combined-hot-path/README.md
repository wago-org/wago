# Combined ARM64 hot-path screen

This temporary overlay combines the empty operand-stack check, counted-loop
entry gate, binary selector gates, binary opcode caching and deferred
control-end state reads. It applies the control-end change to current source,
preserving the later loop-recipe fact handoff. The existing lowering recipes
and fallbacks remain in place. The parent-node opcode stability assumption
required by caching was not independently proved.

ARM64 backend and public runtime suites passed. Fifteen alternating fresh-
process pairs per workload over 173 locally reconstructed IDs, standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave a candidate/control
geometric compile ratio of 1.0054 and mean peak RSS ratio of 0.9996. Native
image sizes matched. Exact bytes, metadata, execution, other feature profiles
and TinyGo were not separately qualified. Host activity and binary layout can
affect small signals, and local hashes do not establish historical bundle
identity. The combined overlay was not adopted. Raw samples and audit are
`/tmp/wago-combined-hot-173.jsonl` and `/tmp/wago-combined-hot-audit.txt` while
available. The shared host lock covered builds, tests and capture.
