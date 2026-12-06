# Exact-main native image comparison

On Darwin ARM64 with standard Go 1.27.1, the public compile API and one
function worker, this check compared exact main
`266b67c7b947b363c04802c3500a10646dd22984` against branch `085285aab`.
It compared SHA-256 and size of `WriteCodeTo` for each image. All **352
comparisons matched**: 173 reconstructed workload IDs, two local-score
stress inputs, and one two-giant-function input, with both default and
explicit bounds checks. Each input was checked against its manifest hash.
The main build used a fresh `git archive` of that exact commit; both builds used
the same caller source for each mode. The shared host lock covered build and
capture. The reconstructed artifacts are not proven to be the historical
report's original artifact bundle.

This is native image equality, not a comparison of all metadata, supported
feature profiles, first-call or steady execution. The receipt is
`/tmp/wago-main-image-refresh-parity.json` while available. Its binary and
manifest hashes identify the tested inputs. The two stress manifests were
`/tmp/wago-zero-score-stress-manifest.json` and
`/tmp/wago-exact-main-giant-manifest.json`.

To reproduce, materialize the reconstructed manifest as described in
`../reconstructed-173/README.md`. Supply the stress manifests as additional
`--manifest` arguments if those fixtures are available. Copy the two caller
files to `.go` paths, build them from a fresh archive of exact main and the
candidate checkout, and run the comparator. For example, using already-built
binaries:

```sh
python3 scripts/compilemem/experiments/exact-main-image/compare.py \
  --manifest /tmp/wago-reconstructed-materialized/manifest.json \
  --baseline-default /tmp/wago-main-image-refresh-default \
  --baseline-explicit /tmp/wago-main-image-refresh-explicit \
  --candidate-default /tmp/wago-current-image-refresh-default \
  --candidate-explicit /tmp/wago-current-image-refresh-explicit \
  --output /tmp/new-image-comparison.json
```

The comparator fails on an input hash mismatch or any image mismatch and
records per-input results. Coordinate intensive builds and capture with the
shared host lock in `/Users/work/LOCK.md`.
