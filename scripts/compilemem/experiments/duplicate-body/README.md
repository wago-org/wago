# Exact duplicate body census

This diagnostic asks whether caching an earlier function's compilation could
help the recorded cohort. It counts functions after the first in each module
with the same decoded function type, local declaration runs and expression
bytes. It hashes the fields together for the census. Equality here is only a
necessary condition for safe compiled-body reuse: function identity, entry
layout, branch hints, relocations, optimization state, source metadata and
other context still need independent proof. It does not measure compile time,
RSS or execution, and does not detect equivalent but differently encoded code.

Run on a materialized manifest whose entries contain `id`, `artifact` and
`sha256`:

```sh
go test ./scripts/compilemem/experiments/duplicate-body
go run ./scripts/compilemem/experiments/duplicate-body /path/to/manifest.json > census.jsonl
```

Each input's SHA-256 is checked before decoding. Relative artifact paths are
resolved from the manifest directory. The output contains one JSON object per
workload, with function count, expression bytes and duplicate counts and bytes.
The test includes a duplicate control and changes its local declarations to
check the negative case.

On the 173 ID-matched reconstruction described in `../reconstructed-173`, the
census recorded 1,043 local function appearances and 868,694 body bytes across
all workload entries. It found **zero** repetitions of the exact type, local
runs and body within a module. Repeated workload entries are counted separately;
this is not a count of unique artifacts. The result argues against adding a
module-local cache of exactly repeated functions for this cohort. It does not
rule out deduplication in other modules, reuse across modules, or structurally
similar functions. The raw output was `/tmp/wago-duplicate-body-173.jsonl`
(SHA-256 `1ab5eec889587f23bab7554ec13937ab7b8d55ea2a94f2496cc95e6682e896e3`),
using `/tmp/wago-reconstructed-materialized/manifest.json` (SHA-256
`8c9720018de428b4ba48e948576bd949f693bbc1fe83085e6a9f26f176bf7c0a`).
The local artifacts and oracles are hash-verified, but are not proven identical
to the unhashed historical Slipstream report. The shared host lock covered the
build, tests and census.
