# Early backward-call fixups

The serial compiler normally retains per-function relocation records until
the module layout is complete. A one-worker instrumented census of the 173
locally reconstructed workload IDs found 2,585 relocation appearances, of
which 1,772 were non-tail local calls to earlier functions, in 57 workloads.
The instrumented calls meeting that direction test were not in a bounded
prepared-entry candidate, compact layout or streamed output. These are
dynamic counts across workload appearances, not unique calls or timings.

The overlay resolves eligible earlier calls after function emission, retaining
tail and GC-helper relocations, calls from bounded prepared-entry candidates,
omitted targets, compact and streamed output, and any unpatchable relocation
for the original module finalizer. The full-reservation variant retains the
original table capacity. A second variant halves the initial serial relocation
reservation outside compact mode; underestimated tables may still grow. This
is a prototype: its behavior on malformed relocations, metadata, all build
profiles, concurrency and every prepared-entry configuration has not been
fully qualified.

The full-reservation variant passed ARM64 backend and public runtime suites
and matched native image hashes and lengths in 352 comparisons over the 173
IDs, two local-score stress inputs and one giant input, in default and explicit
bounds modes. In 15 alternating fresh-process pairs per ID with standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, its candidate/control
geometric compile ratio was 1.0116 and mean peak RSS ratio 1.0089. The
half-reservation variant passed the ARM64 backend suite and measured 1.0058
compile and 1.0136 RSS in a separate 15-pair screen; native image sizes matched,
but exact image hashes and execution were not checked for that variant. The
host had a busy VM and desktop activity, so small timing movements are noisy.
The local hashes do not establish identity with the historical report bundle.
Neither variant was adopted.

Run `census-overlay.py` and `census.py` for the instrumented direction census;
run `generate.py` or `generate.py --half-capacity` for the two candidate
overlays. Raw outputs are `/tmp/wago-backward-call-census-bounded-173.json`,
`/tmp/wago-backward-call-image-parity.json`,
`/tmp/wago-backward-call-fixups-173.jsonl` and
`/tmp/wago-backward-call-half-173.jsonl` while available. The shared host lock
covered builds, tests, comparisons and censuses.
