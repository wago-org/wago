# ARM64 compiler refactor: first 148-contract comparison

This is an intermediate measurement, not qualification of the compiler goal.
The baseline is main commit `266b67c7b947b363c04802c3500a10646dd22984`;
the candidate is `83b8bce9c`. Both comparison binaries were built with Go
1.27.1 on Darwin ARM64. The host was on AC power, and the shared host lock
covered each batch. Other processes were present; the execution run's starting
load averages were 4.60, 4.11, and 4.67. These are not idle-host results.

The workload manifest contains 148 distinct wasm.fyi artifacts and contracts;
each artifact was checked against its recorded SHA-256 before compilation.
The local manifest SHA-256 is
`74b685db579f3d6d9370d8cc62d55809578087647d00a65e57c2e47c99738209`.
It is a recorded cohort, not a claim that the live catalog cannot change.

| Metric | Candidate / main | Measurement |
| --- | ---: | --- |
| Cold compile | 0.9887 geometric, 0.9912 arithmetic | Median of three paired fresh processes per contract |
| Peak compile-process RSS | 1.0102 geometric and arithmetic | Same fresh processes; includes input and process overhead |
| Steady execution | 0.9978 geometric, 0.9982 arithmetic | Mean of five paired launches, nine timed samples each |

Compile used the public `Compile` path, one function worker and `GOMAXPROCS=1`.
RSS is `/usr/bin/time -l` maximum resident set size for the compile-only
process, not instantiation or guest RSS. The execution adapter prepared each
artifact, ran three warmups and nine timed samples per launch, and checked the
recorded result oracle on each sample. All 148 contracts passed on both builds.
These execution figures are preliminary: five launches and background activity
leave outliers uncertain, and timer resolution affects the smallest operations.
For example, the measured execution ratios included grid pathfinding at 1.100
and ML inference at 1.054; the grid confidence interval included parity.

A separate compile of each artifact compared the SHA-256 and length of its
native image: all 148 candidate images matched main. This checks image bytes,
not every piece of compiled metadata. An earlier large-data-specific comparison
also checked public data metadata for esbuild and SQLite, and tests cover data
ownership after the source and public views are mutated.

The fresh-process compile measurements include noise: only three pairs were
collected and some sub-millisecond individual contracts varied by more than 10%.
The RSS increase is small in absolute terms but opposite the goal. On the
separate larger esbuild sample, the candidate before the final branch-target
filter was 5.5% faster and used 8.2% less peak RSS in an eight-pair comparison.
That data-heavy result does not represent the full cohort.

A subsequent isolated giant-body probe reproduced a slowdown after the branch
filter. Profiles attributed substantial time to native image staging and memory
system calls; changing the staging threshold did not materially improve cold
compile and slightly increased RSS, so that experiment was discarded. The
cause of the slowdown remains unproven.

The requested 30% compile-time and 31% RSS reductions remain unmet. Next work
needs to reduce costs shared by ordinary functions and fixed process overhead,
then repeat cold-process and execution measurements with enough samples to
resolve outliers. Preserve the native-image and result-oracle checks while
changing lowering.

Raw local evidence is under
`/Users/work/Code/Wago/benchmark-evidence/inline-analysis-266b67c7/`:
`full-compile-three.jsonl`, `full-exec-five/`, and `full-native-parity.json`.
The first single-sample execution sweep verified both oracles for all 148
contracts but its summary script divided by zero on a timer-resolution-zero
host-call sample; it is not used for the table above.
