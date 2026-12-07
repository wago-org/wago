# Counted-loop latch entry gate

This overlay checks whether the top control frame is a loop before evaluating
the counted-latch option, call-free state and operand-stack condition for a
`local.get`. The existing latch already requires a top loop, so this is an
early rejection only; the latch recognizer and lowering remain unchanged.

ARM64 backend and public runtime suites passed with the overlay. On 173
locally reconstructed workload IDs, 15 alternating fresh-process pairs per
workload using standard Go 1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`
gave a candidate/control geometric compile ratio of 0.99935 and mean peak RSS
ratio of 1.00025. Native image sizes matched; bytes, metadata, execution and
other feature profiles were not separately qualified. The machine was on AC
with an active VM and desktop processes. The tiny difference is not evidence
of an improvement, so the overlay was not adopted. The inputs are locally
hash-verified reconstructions, not a verified historical report bundle.
Raw samples and interference audit are `/tmp/wago-latch-entry-gate-173.jsonl`
and `/tmp/wago-latch-entry-gate-audit.txt` while available.
