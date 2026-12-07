# ARM64 loop source effects

The ARM64 backend's existing loop lookahead now accumulates a conservative
union of Wasm source effects while it collects local-write and loop-recipe
facts. It uses the shared scalar opcode descriptors and, after decoding a
prefix, the shared prefixed-opcode descriptors. This is a bounded loop summary,
not a second instruction IR or a replacement for validation.

The summary becomes usable only after the matching loop end is decoded. A
truncated instruction, invalid immediate, exhausted work budget, or absent
lookahead leaves it incomplete, and every effect query then answers
conservatively. Nested instructions contribute to the enclosing loop; bytes
inside immediates are never treated as instructions. Calls and unclassified
instructions include all possible effects. GC instructions currently remain
unknown rather than relying on incomplete subopcode knowledge.

The first consumer is the GC array-copy loop recognizer: it is skipped only
when a complete summary proves that the loop has no GC effect. The recognizer
still checks its entire pattern, and an incomplete summary uses the existing
path. No instruction is reordered. Source memory effects, possible traps, native
register clobbers and safepoints remain distinct; proving a bound does not
erase a memory dependency.

The shared effects, ARM64 backend and public runtime suites passed, including
the retained GC array-copy execution and trap cases. Register-check and focused
no-GC and no-SIMD configurations passed. The local 163-contract snapshot gave
326 matching native images in default and explicit bounds modes. A 30-pair
compile-only guardrail on Go 1.27.1 Darwin ARM64, one worker and `GOMAXPROCS=1`,
measured a 1.0089 candidate/current geometric compile ratio and 1.0015 RSS
ratio. The host was not isolated; these measurements do not prove a precise
cost or establish execution timing parity. Raw capture and summary are
`/tmp/wago-loop-effects-163.jsonl` and
`/tmp/wago-loop-effects-163-summary.json` while available.

The ARM64 deferred-load path also uses a shared source-effect ordering proof
before allowing a read to remain deferred across a later scalar store. The
proof requires an independently established nontrapping read, unshared memory,
an equal dynamic base, and disjoint ranges. Synchronization, unknown effects,
overlap, a missing trap proof, or a missing base proof reject the motion. In
explicit-bounds mode the read descriptor starts with a bounds-trap dependency;
the already-emitted bounds proof removes that trap while preserving the memory
read. Guard-backed loads remain conservative. A later store may itself trap:
the earlier read is already proved nontrapping and has no externally visible
effect on unshared memory.

The shared and ARM64 backend suites, public runtime suite (including
`TestARM64MemoryEffectsAcrossBoundsProofAndTrap`), register checks and
codegen-statistics suite passed for this integration. The latter checks that a
disjoint load remains deferred while an overlapping load is forced. All 326
default/explicit-bounds native images matched the immediately preceding branch
on the local snapshot. This is not an execution timing comparison.

Deferred arithmetic and comparison nodes in the existing ARM64 operand arena
now retain their own source-effect class in previously unused payload bits.
Known integer divide/remainder operations carry a possible trap; explicitly
listed pure operations carry none; an unknown future operation carries all
effects conservatively. Children keep their own effects in physical source
order: the parent bit is not a subtree summary. Trap materialization consumes
these facts, and the inline-tail trap optimization rejects unknown effects.
Changing an opcode updates the class, and changing the node depth preserves it.
The node remains pointer-free and 24 bytes, with no effect side array.

Deferred scalar integer and floating-point memory reads carry a bounds-proof bit
in the existing operand metadata. The read descriptor always retains the Wasm
memory-read effect; an unmarked read remains potentially trapping. Explicit
bounds checks mark a read only after the check is emitted, while guard-backed
reads stay conservative. Pending-trap materialization, load/store motion,
discard, and inline-tail planning now consult that per-read fact. Shared or
indexed memory remains on the existing eager path.

The bounds bit previously overlapped the register-check build's private
live-address marker. That diagnostic state now uses a map keyed by stable
operand IDs and is cleared when its lifetime observer ends; ordinary builds
retain no such map. Detached operands stay tracked until consumed. The ARM64
backend and public runtime suites, register-check and codegen-statistics
configurations passed, and all 326 local native images matched the preceding
branch in default and explicit bounds modes. This checks image parity, not
execution timing. TinyGo 0.41.1 with Go 1.25.8 also built the Linux ARM64
compile caller and compiled tiny-add and the signed-constant/trap fixture;
those smoke checks do not execute the guest.

The ARM64 backend and public runtime suites, register-check and
codegen-statistics configurations, and focused no-sign-extension tests passed.
The test covers all 256 opcode values and opcode/depth mutation. All 326 native
images matched the preceding branch for the local snapshot in default and
explicit bounds modes. TinyGo 0.41.1 with Go 1.25.8 built the Linux ARM64
compile-only caller and compiled tiny-add and the 129-function signed-constant
and trap fixture in a Linux container. That smoke check does not execute the
guest or establish TinyGo performance.

This integration does not yet provide general per-instruction effects to scheduling,
function summaries to callers, function-wide register planning, or a
validator-to-backend handoff. Those remain separate work; none can infer safe
motion solely from this union.
