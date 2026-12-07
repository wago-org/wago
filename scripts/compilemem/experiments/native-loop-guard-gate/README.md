# Shared native-loop guard gate

Three native loop finalizers independently reject guard-mode functions. This
overlay checks that common condition once at their two call sites, retaining
the existing planners unchanged for explicit-bounds functions.

ARM64 backend and public runtime suites passed. Fifteen alternating fresh-
process pairs per workload across 173 reconstructed local IDs, standard Go
1.27.1 on Darwin ARM64, one worker and `GOMAXPROCS=1`, gave a candidate/control
geometric compile ratio of 1.0121 and mean peak RSS ratio of 1.0025. Native
image sizes matched; exact bytes, metadata, execution, other feature profiles
and TinyGo were not independently qualified. Host activity and code layout
affect the result; the local artifact hashes do not establish identity with
the historical report bundle. The overlay was not adopted. Raw samples and
host audit are `/tmp/wago-native-loop-guard-gate-173.jsonl` and
`/tmp/wago-native-loop-guard-gate-audit.txt` while available. The shared host
lock covered builds, tests and capture.
