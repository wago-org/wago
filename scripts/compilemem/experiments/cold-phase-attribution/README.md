# Cold compile phase attribution

This diagnostic uses temporary Go overlays and an identical compile-only caller
to locate costs; it does not change the production compiler. From the repository
root, generate both overlays with:

```sh
python3 scripts/compilemem/experiments/cold-phase-attribution/frontend-overlay.py
python3 scripts/compilemem/experiments/cold-phase-attribution/backend-overlay.py
cp scripts/compilemem/experiments/cold-phase-attribution/caller.go.txt /tmp/wago-cold-phase-caller.go
go build -overlay /tmp/wago-full-phase-overlay/overlay-backend.json \
  -o /tmp/wago-full-phase-overlay/backend-probe /tmp/wago-cold-phase-caller.go
```

The generated `compare.py` and `compare-backend.py` accept the same options as
`scripts/compilemem/compare-darwin.py`. The former instruments frontend stages;
the latter instruments both frontend and backend. Use a baseline built from the
same caller and source without an overlay. Verify input hashes and coordinate
builds and measurements through the host's shared lock. Overlays target source
text and must be inspected if source changes; failure to apply is not an excuse
to silently omit a timing boundary.

On Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`, 15 fresh-process
pairs for each of the 173 reconstructed local workload IDs gave mean ratios
of workload-median phase times to their uninstrumented workload-median compile
times as follows:

| Phase | Frontend overlay | Backend overlay |
| --- | ---: | ---: |
| Decode | 4.05% | — |
| Validation | 7.12% | — |
| Complete backend | 72.19% | 72.12% |
| Backend hint collection | — | 6.56% |
| Backend function loop | — | 60.74% |
| Backend remainder | — | 4.82% |
| Publication call | 1.67% | — |

The function loop includes code-buffer operations and finalization, not just
instruction selection. Backend remainder includes setup and module fixups.
These are ratios of separately measured medians, not additive phase shares or
strict speedup ceilings. Timing calls, stderr output and binary-layout changes
perturb the result: the frontend and backend overlays respectively measured
1.0117 and 1.0343 times the uninstrumented compile geometric mean. The host
was not isolated from unrelated activity. The reconstructed artifacts have
verified hashes but cannot be proven identical to the historical report's
artifacts. Raw samples and summaries: `/tmp/wago-full-phase-173.jsonl`,
`/tmp/wago-full-phase-173-summary.json`, `/tmp/wago-backend-phase-173.jsonl`
and `/tmp/wago-backend-phase-173-summary.json`.
