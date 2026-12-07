# Host layout and cold-process residency

This diagnostic tests the effect of Go linker function layout, not a Wago
compiler change. The same public compile caller and production source at
`ad8e51742` were built with standard Go 1.27.1 on Darwin ARM64, normally and
with `-ldflags '-randlayout N'` for four seeds. The callers use one worker and
`GOMAXPROCS=1`. Each screen used nine alternating fresh-process pairs for each
of 173 locally reconstructed, hash-checked workload IDs.

| Random seed | Compile-time geometric ratio | Peak-RSS geometric ratio |
| --- | ---: | ---: |
| 1 | 0.8597 | 1.1922 |
| 2 | 0.8356 | 1.2022 |
| 3 | 0.8614 | 1.1855 |
| 4 | 0.8549 | 1.1869 |

Ratios are randomized/normal; native image sizes matched in these screens.
The randomized layouts have substantially more host text resident before the
compile timer begins, as shown by the following separate diagnostics.
This is not a recommendation to use randomized layouts.

The same retained-compiler caller was built normally and with seed 2. Across
nine fresh-process pairs per ID, its mean workload-median pre-compile peak RSS
was 5,561,468 versus 7,802,856 bytes. In a separate 15-pair full-compile
capture with those binaries, compile time had geometric ratio 0.8326 and peak
RSS 1.1969. Separate process high-water marks are not additive.

`vmmap.go.txt` and `vmmap.py` took individual snapshots of tiny-add in a
separate pair of binaries. The normal executable's own `__TEXT` mapping had
1,824 KiB resident before compile and 2,592 KiB after; seed 2 had 3,904 KiB
before and 3,984 KiB after. These are individual live snapshots, include shared
mapping residency, and are not peak process RSS. They support, but do not
prove, the interpretation that layout shifts some page-fault work before the
measured compile call.

`wall-compare.py` additionally times the parent process's invocation of
`/usr/bin/time` and the compiler caller. In 15 pairs per ID, seed 2/normal
geometric ratios were 0.8360 for the caller's `Compile` timer, 1.0145 for the
parent-observed process wall time, and 1.2014 for peak RSS. The latter wall
time includes process creation, `/usr/bin/time`, input read, configuration and
output; it is not pure startup or compilation. This comparison demonstrates
why a timed-region gain must be considered alongside startup and RSS.

Builds and each independent capture used the shared host lock. The host had
active background workloads. Native image bytes, metadata, execution and other
feature profiles were not qualified. The local artifacts are not proven
identical to the historical report's sealed bundle. Raw captures are
`/tmp/wago-randlayout-{1,2,3,4}-173.jsonl`,
`/tmp/wago-randlayout-floor-173.jsonl`,
`/tmp/wago-randlayout-retained-173.jsonl`, and
`/tmp/wago-randlayout-wall-173.jsonl`, with adjacent audit files. Mapping
snapshots are `/tmp/wago-layout-vmmap-{normal,random}-{floor,compiled}.txt`.

To repeat, build `scripts/compilemem/darwin` normally and with the desired
linker seed, then run `wall-compare.py` as the existing Darwin comparison
driver. For mappings, copy `vmmap.go.txt` to a `.go` path, build both variants,
and adjust the artifact and binary paths in `vmmap.py`. Coordinate all builds
and captures through `/Users/work/LOCK.md`.

## Branch versus main process wall time

The original identical-caller binaries for exact main
`266b67c7b947b363c04802c3500a10646dd22984` and production branch source
`ad8e51742` were measured with the process-wall driver, 30 alternating
fresh-process pairs for each of the 173 reconstructed IDs. Branch/main
geometric ratios were 0.8862 for the `Compile` timer, 0.9294 for peak RSS,
and 0.9969 for parent-observed process wall time. The arithmetic mean of
per-workload process-wall ratios was 1.0001. Mean workload-median wall times
were 12.396 ms on main and 12.340 ms on the branch. These wall times include
the launcher and other non-compile work; they do not contradict the narrower
compile-timer result, and the two timings must not be subtracted as exact
phase costs. Native sizes matched.

The machine had multiple active CPU-heavy Node processes and other activity;
this noisy capture does not resolve small process-wall differences. The host
lock covered the capture. Raw samples and host audit are
`/tmp/wago-main-branch-wall-173.jsonl` and
`/tmp/wago-main-branch-wall-audit.txt`.

## Main and branch executable-text snapshots

`main-branch-vmmap.py` used the same `vmmap.go.txt` caller built from exact
main `266b67c7b947b363c04802c3500a10646dd22984` and branch production source
`ad8e51742`. Each input hash was checked. One live snapshot per revision,
workload and phase on Darwin ARM64 showed the following resident KiB in each
executable's own `__TEXT` mapping:

| Workload | Main before / after compile | Branch before / after compile |
| --- | ---: | ---: |
| Tiny add | 1,808 / 2,976 | 1,808 / 2,592 |
| CoreMark | 1,792 / 3,328 | 1,808 / 2,848 |
| PCRE2 | 1,792 / 3,328 | 1,808 / 2,784 |

These are single snapshots in separate processes, include shared file-backed
residency, and are not peak RSS or a causal attribution. The branch executable
mapping was 5,520 KiB versus 5,440 KiB for main. The lower post-compile text
residency is consistent with the separate peak-RSS comparison and motivates
further locality work; it does not by itself prove the cause of the difference
or quantify a savings ceiling. The shared host lock covered build and capture.
Snapshots are `/tmp/wago-main-branch-vmmap-*.txt`. The script's binary,
manifest and output paths are local and must be adjusted for another checkout.
