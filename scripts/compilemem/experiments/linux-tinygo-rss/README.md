# Linux ARM64 TinyGo RSS comparison

This is a compile-only diagnostic for TinyGo binaries. It is separate from the
standard-Go Darwin baseline and from instantiate, guest and steady-execution
measurements. The C launcher is measurement tooling only; Wago and its
compiler remain Go. A compiled caller reads one artifact, times public `Compile`
with one function worker, records its Linux `VmHWM` before and after closing
the compiled image, and prints native image size. It does not instantiate or
invoke the guest. The launcher forks the caller from a small process and adds
its `wait4` high-water reading. The Python driver checks input hashes and
records the maximum of the two self-reported high-water marks and `wait4`.
The two kernel accounting sources sometimes differ, and this measurement is
not a proof of the process peak after its final status read.

A large parent can contaminate `wait4` across fork/exec. In a Linux ARM64
control using the same tiny-add executable, a normal small launcher reported
1,928 KiB through `wait4` and the child's own post-exec `VmHWM` was 1,956 KiB.
When the launcher first touched 64 MiB, `wait4` rose to 65,936 KiB while the
child's `VmHWM` was 1,952 KiB. The original Python-direct capture read the
same 28.36 MiB `wait4` peak for all 5,190 child processes and is invalid as a
per-executable RSS comparison. `WAGO_RSS_PARENT_MIB` exists only to reproduce
the launcher control; the benchmark driver clears it.

The historical Slipstream report's **25.60 MiB for every Wago workload** is
consistent with this failure mode, and Slipstream's current RSS reporter notes
that `getrusage` can include a launcher's pre-exec peak. The historical sealed
bundle and collector trace were not available here, so this does **not** prove
why that report was constant or reconstruct its true RSS.

To reproduce, build both binaries from the same caller with identical TinyGo,
Go and target settings, one against the exact main source and one against the
candidate source. For example, on the host used for this capture, with each
checkout as the working directory:

```sh
cp scripts/compilemem/experiments/linux-tinygo-rss/caller.go.txt /tmp/caller.go
# Set GOROOT and PATH to a TinyGo-supported Go toolchain first.
GOOS=linux GOARCH=arm64 tinygo build -o /tmp/candidate /tmp/caller.go
cc -O2 -Wall -Wextra -x c -o /tmp/rss-launcher \
  scripts/compilemem/experiments/linux-tinygo-rss/launcher.c.txt
python3 scripts/compilemem/experiments/linux-tinygo-rss/compare.py \
  --baseline /tmp/main --candidate /tmp/candidate \
  --baseline-revision MAIN_SHA --candidate-revision CANDIDATE_SHA \
  --launcher /tmp/rss-launcher --manifest /path/to/manifest.json \
  --root / --output /tmp/paired.jsonl --pairs 15
python3 scripts/compilemem/summarize-darwin.py \
  --manifest /path/to/manifest.json --pairs 15 /tmp/paired.jsonl
```

Build the launcher for the Linux host or container on which it runs. The
manifest must be a JSON array of `id`, `artifact` and `sha256`; relative
artifact paths are resolved against `--root`. The summary script's input format
is platform-independent despite its historical name. Coordinate all builds and
captures with the host lock. Record toolchain versions, host conditions, exact
source revisions and binaries. The tracked caller is formatted and licensed;
the measured caller had identical logic but a different source-file hash.

## 2026-12-06 capture

Linux ARM64 in Docker, TinyGo 0.41.1 with Go 1.25.8, `GOMAXPROCS=1`, one
worker; 15 alternating pairs per each of the 173 reconstructed local workload
IDs. Main was `266b67c7b947b363c04802c3500a10646dd22984`; candidate production
source was `c5aa49b0f`. The host was not isolated from a VM and other activity.
The local artifacts are hash-verified but not proven identical to the historical
report's unhashed artifacts.

| Metric | Exact main | Candidate | Candidate/main |
| --- | ---: | ---: | ---: |
| Mean of per-workload median compile times | 1.227 ms | 1.162 ms | 0.910 geometric; 0.912 arithmetic mean ratio |
| Mean of per-workload median RSS | 1.971 MiB | 1.994 MiB | 1.0116 geometric; 1.0116 arithmetic mean ratio |

All 173 native **sizes** matched; exact bytes, first call, steady execution and
result oracles were not tested for this comparison. A 40-pair outlier repeat
for PCRE2 and yyjson gave median paired compile ratios of 0.993 and 1.002,
with bootstrap intervals [0.974, 1.009] and [0.992, 1.022]; these remain noisy
and are not execution results. Both TinyGo builds emitted LLVM warnings about
reserved registers in asm clobber lists. A preceding TinyGo smoke had executed
only tiny-add; it does not establish full TinyGo correctness.

The observed after-close `VmHWM` grew in 3,413 of 5,190 samples relative to the
pre-close read (median increase 4 KiB, maximum 12 KiB). One sample reported a
lower value after close, so normalization takes the maximum of both reads and
the launcher's `wait4` value. Two previous 15-pair captures stopped their
in-process RSS read before close and measured compile ratios 0.911 and 0.905;
they are directional rather than process-lifetime peak claims.

Measured caller SHA-256 was
`6aa4a9c08ec93808c98008e09c3db15d053d53c8057d5caa3842561e874ee9ce`;
main and candidate executable SHA-256 values were respectively
`9a6de99a04bdc2a565f7d379c9c218d14d4ba1f5d96e8f737ebe1de380985b04` and
`8c4561c0a19cf68b04638a32f64536672ea0a9f64e7b4446ff2f1cde20bce054`.
Raw and normalized samples, checked summary, and outlier repeat are
`/tmp/wago-tinygo-main-after-close-173.jsonl`,
`/tmp/wago-tinygo-main-after-close-normalized-173.jsonl`,
`/tmp/wago-tinygo-main-after-close-173-summary.json`, and
`/tmp/wago-tinygo-large-repeat-v2.jsonl`.
