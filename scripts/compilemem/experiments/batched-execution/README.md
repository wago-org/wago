# Batched stateless execution check

The runner sends multiple invocations per steady-state sample to the existing
wasmbench Wago adapter. It permits batching only for contracts marked
`stateless` and without vector scenarios, checks each sample's reported
operation count and oracle verification, and reports per-operation timings.
Each adapter verifies every returned result after the measured batch. This
reduces timer quantization for short calls but also includes the adapter's
per-invocation result copying, so it is not a pure native-instruction timing.
It does not qualify fresh-instance, stateful, or vector contracts.

If any measured sample for a workload has zero duration, the runner reports
the zero counts and sets that workload's ratio and interval to null. It still
keeps the verified oracle receipts; the quantized samples cannot support a
timing comparison. Increase the batch size where the contract permits it.

For example, with materialized workloads and adapters built from the same
harness against exact main and the branch:

```sh
python3 /Users/work/benchmark-lock.py --wait --planned-minutes 10 \
  --owner 'wago: batched execution parity' -- \
  python3 scripts/compilemem/experiments/batched-execution/runner.py \
  --root /tmp/wago-reconstructed-materialized --out /tmp/wago-batched-check \
  --scenario steady --launches 20 --samples 15 --operations 128 \
  --baseline-binary /tmp/wago-exec-refresh-main \
  --candidate-binary /tmp/wago-exec-refresh-branch \
  --workload applications/document-optimal-wrap
```

On Darwin ARM64 with Go 1.27.1 and `GOMAXPROCS=1`, 11 short stateless
reconstructed workloads were each measured for 20 alternating pairs of fresh
processes, with 15 measured samples of 128 operations per launch. All oracles
passed and none of the 6,600 measured samples had zero duration. The mean of
workload paired ratios was 1.0013 geometric and 1.0013 arithmetic. These 11
were selected for short execution times; they are not a representative full
corpus result. Initially hash join measured 1.0115 with exploratory 95%
interval [1.0017, 1.0207]. A 60-pair, 30-sample repeat measured 0.9936
[0.9836, 1.0032]; optimal wrap measured 0.9993 [0.9937, 1.0049]. A separate
same-main-binary control measured 0.9976 [0.9912, 1.0037] for hash join and
0.9947 [0.9879, 1.0014] for optimal wrap. Intervals are exploratory and not
adjusted for multiple comparisons. The host had substantial unrelated VM and
desktop activity; the artifact bundle is locally hash-verified but is not
proven identical to the historical report.

The exact main revision is `266b67c7b947b363c04802c3500a10646dd22984`;
the branch adapter was built from production code at `ad8e51742`. Binary
SHA-256s are `a8a6b5a9a8f07a569cdac7df728feafba3384a72b7a2553bf9c9723c7b5fd546`
and `1687f0a290ecf98fedd0e9b59e27f38a0763a18e47393cf5631b5774f6727aa2`.
Raw receipts, summaries and audits are `/tmp/wago-batched-exec-11/`,
`/tmp/wago-batched-exec-repeat/` and `/tmp/wago-batched-exec-self/` while
available. The shared lock covered each independent batch.

## Expanded stateless run

`--stateless-only` selects eligible contracts, and `--calibration-summary`
sets a fixed batch size per contract from an earlier baseline-only summary.
`--operations` caps that size and `--target-sample-ns` chooses the approximate
duration; missing or zero estimates use the cap. The selected sizes are
recorded with the workloads, and the adapter still checks every result. This
calibration is a batching heuristic, not a measurement of the new candidate.

An expanded Darwin ARM64 run covered all 104 eligible stateless contracts,
20 paired launches and 15 samples each, with a 128-operation cap and 100 µs
target. All result checks passed and all 62,400 timed samples were nonzero.
The arithmetic mean of the per-workload mean paired ratios was 1.4876 and the
geometric mean was 1.2891, but these are dominated by extreme noise: one
individual paired ratio exceeded 400. These aggregates do not establish a
performance regression or parity.

Seven apparent outliers were repeated with 40 launches and 30 samples; a
separate same-main-binary control used the same settings. Sobel and Kruskal
remained noisy apparent regressions in the repeat. A further 60-pair repeat
with a 1 ms batching target measured Sobel at 1.077 with exploratory 95%
interval [0.983, 1.169], and Kruskal at 1.082 [0.985, 1.189]. Both intervals
include parity; they are not proof of parity and are not adjusted for multiple
comparisons. Existing native-image hash parity and the same-binary control do
not establish identical runtime behavior. The host had active background work,
and these are locally reconstructed artifacts rather than the historical
sealed bundle. Fresh-instance contracts remain outside this batched run.

The captures and audits are `/tmp/wago-batched-stateless-104/`,
`/tmp/wago-batched-stateless-outliers/`, `/tmp/wago-batched-stateless-control/`
and `/tmp/wago-batched-stateless-deep/`. Each independent timing capture held
the shared host lock.
