# Direct source-order run

This overlay extracts the existing `local.get` lowering and adds a source-order
run for local reads, i32/i64 constants and pure integer opcodes. Unlike the
earlier `simple-source-run` probe, admitted instructions dispatch directly
inside the run rather than returning through the full opcode switch. The run
falls back for effects, control, active store forwarding, select grouping,
streaming reduction, stack rewinds, profiling and register-check builds.
This is a prototype; its full instruction-boundary invariants, invalid-input
handling, effect ordering and metadata were not independently proved.

ARM64 backend and public runtime suites passed. Fifteen alternating fresh-
process pairs per workload across 173 reconstructed local IDs, standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave a candidate/control
geometric compile ratio of 1.0028 and mean peak RSS ratio of 1.0076. Native
sizes matched; exact bytes, execution and other feature profiles were not
qualified. The host was on AC but a VM and other applications were heavily
active. The local hashes do not establish identity with the historical report
bundle. The overlay was not adopted. Raw samples and host audit are
`/tmp/wago-direct-source-run-173.jsonl` and `/tmp/wago-direct-source-run-audit.txt`
while available. The shared host lock covered builds, tests and capture.
