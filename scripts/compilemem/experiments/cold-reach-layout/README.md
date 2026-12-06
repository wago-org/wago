# Cold reach host layout screens

These temporary Go overlays reorder host compiler functions, without intending
to change Wasm lowering. They are not production source changes. Function
reach was derived from the previous 148-artifact coverage capture under
`/tmp/wago-common-coverage/`: each positive `go tool cover -func` result counted
once per artifact. The instrumented coverage build was at dirty revision
`4b811f92fcb651aa6594ae0dff383949c797e498`; coverage changes the binary and
reach is not a timing measure. Current declarations were joined by package,
source basename after removing `aaa_00_`, and function name. Four duplicate
keys could match more than one declaration, and changed/missing declarations
could not be perfectly matched. The ranked lists record that approximate join.
They are not a production layout specification.

On Darwin ARM64, standard Go 1.27.1, one worker and `GOMAXPROCS=1`, alternating
fresh-process pairs over 173 reconstructed workload IDs gave these geometric
candidate/control ratios against production source `2418ab6e5`:

| Temporary layout | Pairs per ID | Compile | Peak RSS |
| --- | ---: | ---: | ---: |
| 795 functions in per-function companions, exact reach order | 15 | 0.98996 | 0.99024 |
| Same, repeat | 30 | 0.99089 | 0.98989 |
| Same functions in four broad reach bands, 172 companions | 15 | 0.99902 | 1.00145 |
| 430 highest-reach functions in four exact reach bands, 94 companions | 15 | 1.00168 | 1.00034 |

The per-function result is repeatable at about 1%, but it requires nearly 800
companion files and does not justify that source churn on this evidence. The
other variants did not reproduce the gain. Every pair had matching native
image sizes; exact bytes, metadata, execution and other feature profiles were
not qualified. A VM and other processes were active; the machine was on AC.
These screens do not meet the compile or RSS targets. Local artifact hashes
are verified but cannot establish identity with the historical report's sealed
bundle.

The raw captures are `/tmp/wago-cold-ranked-layout{,-repeat}-173.jsonl`,
`/tmp/wago-coarse-layout-173.jsonl`, and `/tmp/wago-top-layout-173.jsonl`,
with matching `-summary.json` files. The two saved generators show the exact
per-function and grouped overlay construction; their temporary paths and
repository root are hard-coded for this checkout and they invoke
`/Users/work/go/bin/goimports`. `ranks-*.txt` are the matched declaration
lists. The top variant used the grouped generator with rank at most three and
one band per rank. `inventory.go.txt` generated the current declaration list.
Build and measurement batches used the shared host lock in `/Users/work/LOCK.md`.
