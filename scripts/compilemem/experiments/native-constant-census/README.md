# Native loop-constant prefilter census

The ARM64 native loop-constant pass scans finalized native words for repeated
multiword constants. This diagnostic records the code length, number of MOVK
words, and whether the existing prefilter accepts each eligible function
attempt. Counters come from an instrumented one-worker public compiler and are
not timings. The proposed earlier-scan handoff would need a separate proof that
intervening peepholes cannot introduce or rearrange relevant move sequences;
this census does not provide that proof.

Across the 173 hash-verified reconstructed IDs, the default Darwin guard-mode
caller reached no eligible attempts. An explicit-bounds caller reached 195
attempts with 324,672 bytes of native code; nine passed the existing prefilter.
Thirty-five attempts in 17 workloads had no MOVK words. Forty-eight attempts
in 22 workloads had fewer than three MOVKs, accounting for 44,176 bytes. Fewer
than three MOVKs precludes the existing repeated-constant shape at the point
of this census, but the counts do not show what an earlier scan would observe
before peephole rewrites. Inputs are locally hash-verified but not proven to be
the historical report bundle. No production change was made.

Run `generate.py`, build an instrumented public compile caller using the
overlay, then pass the manifest, probe and output path to `census.py`. Default
and explicit receipts were `/tmp/wago-native-constant-census-173.json` and
`/tmp/wago-native-constant-explicit-173.json` while available. The shared host
lock covered the builds and censuses.
