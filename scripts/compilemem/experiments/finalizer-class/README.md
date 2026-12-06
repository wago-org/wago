# ARM64 finalizer instruction-class dispatch experiment

This is a discarded overlay experiment, not production code. It groups the existing native finalizer's per-word checks by `word & 0x1c000000`, retaining the existing checks and rewrite order within each class. It modifies both the Darwin loop-free fast path and the general scan. The generator expects the source shape at production commit `2418ab6e5`; its textual extraction must be reviewed if that source changes.

On Darwin ARM64 with standard Go 1.27.1 and GOMAXPROCS=1, alternating fresh processes over 173 locally reconstructed workload IDs gave the following candidate/control geometric ratios:

| Pairs per workload | Compile time | Peak RSS |
| --- | ---: | ---: |
| 15 | 0.99817 | 0.99572 |
| 30 | 0.99890 | 0.99580 |

The control was the same branch without this overlay, not main. Native image sizes matched. The machine had active VM load, and these small differences may reflect noise or code layout; they do not justify retaining the added complexity. Exact image bytes and metadata, execution performance, and TinyGo were not independently qualified for this experiment. The 173 IDs were locally reconstructed and are not verified as the exact historical artifact bundle. Raw captures are `/tmp/wago-finalizer-class-173.jsonl` and `/tmp/wago-finalizer-class-repeat-173.jsonl`, with corresponding `-summary.json` files, while they remain available.

An initial prototype mistakenly used byte-sized class labels against a full-word mask; an ARM64 backend test and runtime suite failed. The corrected overlay passed the ARM64 backend and public runtime suites, plus the ARM64 `wago_regalloccheck` suite, before the measurements above.

To regenerate the overlay and run the tests, coordinate CPU-intensive commands through the shared host lock described in `/Users/work/LOCK.md`:

```sh
python3 scripts/compilemem/experiments/finalizer-class/generate.py
go test -overlay /tmp/wago-finalizer-class-overlay.json ./src/core/compiler/backend/railshot/arm64 ./src/wago
go test -tags=wago_regalloccheck -overlay /tmp/wago-finalizer-class-overlay.json ./src/core/compiler/backend/railshot/arm64
```

The generator writes the replacement source and overlay configuration under `/tmp`; it does not edit production source. The result depends on the current checkout and should be inspected before use.
