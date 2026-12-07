# Empty operand-stack check

This temporary overlay replaces eight comparisons of `f.depth()` with zero by
checking the stack sentinel directly. The depth walk counts at least one root
whenever the sentinel's predecessor is not the sentinel; other depth queries
continue to use the existing walk. The ARM64 backend and public runtime suites
passed with the overlay.

On 173 locally reconstructed workload IDs, standard Go 1.27.1 on Darwin
ARM64 with one worker and `GOMAXPROCS=1`, the first 15 alternating fresh-process
pairs per workload gave a candidate/control geometric compile ratio of 0.9875
and a mean peak RSS ratio of 1.0045. A 30-pair repeat gave 1.0035 and 1.0046,
respectively. Native image sizes matched; exact bytes, metadata, execution and
other feature profiles were not separately qualified. The host was on AC with
a heavily active VM and desktop processes. The inconsistent compile result
and higher RSS do not support adopting the overlay. Local artifact hashes are
verified but do not establish identity with the historical report bundle.

Raw samples and interference audits are `/tmp/wago-empty-operand{,-repeat}-173.jsonl`
and `/tmp/wago-empty-operand{,-repeat}-audit.txt` while available.
