# First serial attempt reset screen

This discarded ARM64 overlay marks a serial scratch owner as pristine when it
is acquired and skips the ordinary scratch reset and `fn` zeroing on the first
function attempt. Later functions and retries use the existing reset. The
owner-release path reconstructs its scratch and clears retained control storage,
while module setup may preallocate local arrays before the first attempt. This
is a lifecycle hypothesis, not an established invariant for all configurations;
low-level callers and parallel workers retain the existing reset in the overlay.
It is not production code.

The ARM64 backend and public runtime suites passed under the overlay. Those
suites include repeated compilation, a late-invalid-body test and worker-reset
failure tests, but they do not constitute a dedicated proof of every serial
owner failure, reuse, concurrency or configuration path. Exact image bytes,
metadata, execution and TinyGo were not independently checked.

On Darwin ARM64 with Go 1.27.1, `GOMAXPROCS=1`, one worker and 15 alternating
fresh-process pairs per reconstructed ID, the candidate/control geometric
ratios were 0.99891 for compile time and 1.00043 for peak RSS. Native image
sizes matched in every pair. The control was production commit `2418ab6e5`,
not main. The host was not isolated, and local artifact hashes do not prove the
historical report's exact artifacts. The small result does not justify the
additional scratch-owner lifecycle state. The raw capture and summary are
`/tmp/wago-first-reset-173.jsonl` and `/tmp/wago-first-reset-173-summary.json`
while available.

To regenerate the overlay from the repository root:

```sh
python3 scripts/compilemem/experiments/first-attempt-reset/generate.py
go test -overlay /tmp/wago-first-reset-overlay.json ./src/core/compiler/backend/railshot/arm64 ./src/wago
```

The generator uses asserted source substitutions and writes only under `/tmp`.
Coordinate intensive builds, tests and measurements with the shared host lock
in `/Users/work/LOCK.md`.
