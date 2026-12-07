# Straight-line scalar finalizer census

A non-production overlay copies the native bytes immediately before
`finalizePeepholes` for straight-line shared-scalar functions with compaction
off and no indexed-base reuse, then counts functions whose bytes changed.
The instrumentation allocates and does not measure performance. It does not
check finalizer metadata, options, all source shapes or other configurations.

On the 173 reconstructed workload IDs, Go 1.27.1 Darwin ARM64 and one worker,
316 eligible function attempts were seen across 11 workloads; none had a
peephole byte change. Of those, 300 were frame-elided, adapter-free functions
in `wago/many_funcs/run`; the other 16 had host adapters. This census does not
prove that a scalar finalizer bypass is generally correct: comparison lowering,
adapters, branch targets, metadata and finalizer options still need proofs.
It suggests that this narrow bypass would address a very concentrated cohort
rather than the broader target. Inputs are locally hash-verified but cannot be
proven to match the historical sealed bundle. The raw receipt is
`/tmp/wago-scalar-finalizer-census-173.json`, while available. The shared host
lock covered build and census.

Run `generate.py` from the repository root to write an overlay under `/tmp`;
then build a public compile caller with that overlay and pass it, the
materialized 173-ID manifest, and an output path to `census.py`. Source shape
is checked by asserted substitutions. Coordinate intensive work through
`/Users/work/LOCK.md`.
