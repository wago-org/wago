# Host Go inlining diagnostic

This is a build-policy diagnostic, not a source change or a recommended build
flag. It tests whether broadly reducing inlined Go host code could create room
for lower compile-process RSS. It does not disable Wago's Wasm inlining or
native optimizations.

Using the identical lean public compile caller, source `2418ab6e5`, standard
Go 1.27.1 on Darwin ARM64, `GOMAXPROCS=1` and one function worker, 15
alternating fresh-process pairs for each of 173 locally reconstructed workload
IDs gave the following candidate/control geometric ratios:

| Go compiler setting | Compile | Peak RSS |
| --- | ---: | ---: |
| `-l` for the ARM64 backend package | 1.20346 | 1.00902 |
| `-l` for `src/core/compiler/...` | 1.21768 | 1.00025 |

Both are comparisons against the same branch built normally, not against main.
Native image sizes matched in every pair; image hashes, execution and other
build profiles were not qualified. The ARM64 package's host
`compileFuncAttempt` symbol shrank from 24,576 to 18,096 bytes and `bodyLoop`
from 1,840 to 1,264 bytes, but these symbol sizes do not establish resident
page savings. The host was on AC with a busy VM and other processes. These
measurements show that disabling Go inlining broadly is not a viable route to
the goal; they do not rule out individual source-level outlining changes.
The reconstructed artifacts are hash-verified but not proven identical to
the historical report's artifacts.

Two further backend builds set `-d=inlbudgetslack=40` and `=160`. Their Mach-O
`__TEXT,__text` sections both had 2,844,612 bytes; their only differing bytes
were within offsets 16–98, the embedded build identifier. They were not timed:
the compiler settings did not produce distinct host instructions in this
comparison. This does not say how another Go version or inliner configuration
will respond.

Raw timing captures are `/tmp/wago-noinline-arm64-173.jsonl` and
`/tmp/wago-noinline-compiler-173.jsonl`, with adjacent `-summary.json` files,
while available. Rebuild and run from the repository root using the caller in
`../loop-summary/single-loop-caller.go.txt` copied to a `.go` path and the
paired driver in `scripts/compilemem/compare-darwin.py`. For example:

```sh
cp scripts/compilemem/experiments/loop-summary/single-loop-caller.go.txt /tmp/wago-inline-caller.go
go build -o /tmp/wago-inline-control /tmp/wago-inline-caller.go
go build -gcflags=github.com/wago-org/wago/src/core/compiler/backend/railshot/arm64=-l -o /tmp/wago-inline-disabled /tmp/wago-inline-caller.go
```

The documented experiment used `/tmp/wago-darwin-lean-probe.go`; the copied
caller above has equivalent intended behavior but a different source hash.
Use the shared host lock in `/Users/work/LOCK.md` for builds and captures.
