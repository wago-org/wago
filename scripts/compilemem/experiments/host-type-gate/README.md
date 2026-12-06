# Host-call type eligibility gate

This discarded overlay avoids scanning parameter, result and local declaration
types for dynamic host-call eligibility after earlier conditions have already
made that optimization ineligible. The checks can only set eligibility to false;
the overlay does not intentionally change lowering. It applies to the source
shape at production commit `2418ab6e5`; inspect it if the source changes.

On Darwin ARM64 with standard Go 1.27.1, `GOMAXPROCS=1`, one function worker
and 173 locally reconstructed workload IDs, alternating fresh-process
candidate/control geometric ratios were:

| Pairs per workload | Compile time | Peak RSS |
| --- | ---: | ---: |
| 15 | 0.99365 | 0.99734 |
| 30 | 0.99631 | 0.99778 |

An earlier version of this same gate was already screened on 148 artifacts; see
“Host-call type-check setup gate (discarded)” in
`docs/compiler-refactor-cohort-2026-12-05.md`. That screen measured 1.0111
compile and 1.0016 peak RSS candidate/control. The repeat here was redundant,
and the conflicting small movements reinforce the decision to discard it.

The control was the current branch without the overlay, not main. Native image
sizes matched in every pair. The ARM64 backend and public runtime suites passed
with the overlay; exact native image bytes, metadata, other feature profiles,
execution performance and TinyGo were not independently qualified. An active
VM and other processes were present, and small differences can reflect noise
or binary layout. The movement was too small to justify retaining the extra
branch as a measured optimization. The local artifacts and oracles are hashed,
but their identity with the historical report's artifacts is unverified.

The raw captures and summaries are `/tmp/wago-host-type-gate-173.jsonl`,
`/tmp/wago-host-type-gate-repeat-173.jsonl`, and their corresponding
`-summary.json` files, while they remain available. Regenerate and test with:

```sh
python3 scripts/compilemem/experiments/host-type-gate/generate.py
go test -overlay /tmp/wago-host-type-gate-overlay.json ./src/core/compiler/backend/railshot/arm64 ./src/wago
```

Coordinate intensive builds, tests and timing through the shared host lock in
`/Users/work/LOCK.md`. The generator writes only under `/tmp`; it does not
modify the production compiler.
