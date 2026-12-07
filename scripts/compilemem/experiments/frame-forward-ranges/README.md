# Frame-forward opcode range screen

This discarded ARM64 overlay replaces the frame-forwarding opcode bitset
lookup with equivalent range checks in the ordinary per-op driver. A separate
exhaustive check compared the old and new classifications for all 256 byte
values. The ARM64 backend and public runtime suites passed with the overlay.

On 173 locally reconstructed workload IDs, standard Go 1.27.1 Darwin ARM64,
`GOMAXPROCS=1`, one worker and 15 alternating fresh-process pairs per workload,
candidate/control geometric ratios were 1.00259 compile and 1.00232 peak RSS.
The control was production source `ad8e51742`, not main. Native image sizes
matched in every pair. These small changes may be noise or binary-layout
artifacts; exact native images, metadata, execution, TinyGo and nondefault
profiles were not independently qualified. The result does not support
replacing the bitset. The host had unrelated activity, and verified local
artifact hashes do not establish identity with the historical sealed bundle.

The raw capture and summary are `/tmp/wago-frame-forward-ranges-173.jsonl` and
`/tmp/wago-frame-forward-ranges-173-summary.json` while available. From the
repository root, `python3 scripts/compilemem/experiments/frame-forward-ranges/generate.py`
creates the overlay under `/tmp`; it uses an asserted source substitution.
The shared host lock in `/Users/work/LOCK.md` covered builds, tests and capture.
