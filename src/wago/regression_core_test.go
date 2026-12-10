//go:build (linux || darwin || windows) && (amd64 || arm64) && !tinygo

package wago_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wago-org/wago/src/wago"
	"github.com/wago-org/wago/tests/support/regressioncorpus"
	"github.com/wago-org/wago/tests/support/regressiontest"
)

type regressionCoreFixture struct {
	path     string
	coverage string
	mode     string
}

type regressionProvenance = regressioncorpus.Provenance

const (
	regressionFixtureOutcomeMarker = "WAGO_REGRESSION_FIXTURE_OUTCOME="
	regressionFixtureEnv           = "WAGO_REGRESSION_FIXTURE"
)

type regressionFixtureOutcome struct {
	Protocol          string `json:"protocol"`
	Fixture           string `json:"fixture"`
	Nonce             string `json:"nonce"`
	ModulesPassed     int    `json:"modules_passed"`
	ModulesSkipped    int    `json:"modules_skipped"`
	ModulesFailed     int    `json:"modules_failed"`
	AssertionsPassed  int    `json:"assertions_passed"`
	AssertionsSkipped int    `json:"assertions_skipped"`
	AssertionsFailed  int    `json:"assertions_failed"`
}

func regressionOutcomeFromStats(fixture, nonce string, stats specExecStats) regressionFixtureOutcome {
	return regressionFixtureOutcome{
		Protocol: regressiontest.Protocol, Fixture: fixture, Nonce: nonce,
		ModulesPassed: stats.modulesPassed, ModulesSkipped: stats.modulesSkipped, ModulesFailed: stats.modulesFailed,
		AssertionsPassed: stats.assertionsPassed, AssertionsSkipped: stats.assertionsSkipped, AssertionsFailed: stats.assertionsFailed,
	}
}

func (o regressionFixtureOutcome) stats() specExecStats {
	return specExecStats{
		modulesPassed: o.ModulesPassed, modulesSkipped: o.ModulesSkipped, modulesFailed: o.ModulesFailed,
		assertionsPassed: o.AssertionsPassed, assertionsSkipped: o.AssertionsSkipped, assertionsFailed: o.AssertionsFailed,
	}
}

func TestRuntimeRegressionPortCoreManifest(t *testing.T) {
	provenance := loadRegressionProvenance(t)
	if provenance.UpstreamRepo != "https://github.com/bytecodealliance/wasmtime.git" || provenance.SourceRoot != "tests/misc_testsuite" || provenance.WABTRepo != "https://github.com/WebAssembly/wabt.git" {
		t.Fatalf("unexpected Regression/WABT provenance origin: %+v", provenance)
	}
	fixtures := loadRegressionCoreManifest(t)
	if len(fixtures) != 104 {
		t.Fatalf("Regression core manifest has %d entries, want 104", len(fixtures))
	}

	modes := map[string]int{}
	coverage := map[string]int{}
	seen := map[string]bool{}
	for _, fixture := range fixtures {
		seen[fixture.path] = true
		modes[fixture.mode]++
		for _, label := range strings.Split(fixture.coverage, ",") {
			coverage[label]++
		}
		dir := regressionCoreFixtureDir(fixture.path)
		if _, err := os.Stat(filepath.Join(dir, "source.wast")); err != nil {
			t.Errorf("%s source fixture: %v", fixture.path, err)
		}
		switch fixture.mode {
		case "wast-json":
			if _, err := os.Stat(filepath.Join(dir, "commands.json")); err != nil {
				t.Errorf("%s command fixture: %v", fixture.path, err)
			}
			if wasm, err := filepath.Glob(filepath.Join(dir, "commands.*.wasm")); err != nil || len(wasm) == 0 {
				t.Errorf("%s generated modules = %v, %v; want at least one", fixture.path, wasm, err)
			}
		case "direct-go", "direct-invalid", "direct-concurrency":
			if wasm, err := filepath.Glob(filepath.Join(dir, "module.*.wasm")); err != nil || len(wasm) == 0 {
				t.Errorf("%s direct modules = %v, %v; want at least one", fixture.path, wasm, err)
			}
		}
	}

	if modes["wast-json"] != 97 || modes["direct-go"] != 3 || modes["direct-invalid"] != 2 || modes["direct-concurrency"] != 2 || len(modes) != 4 {
		t.Fatalf("Regression core port modes = %v, want wast-json=97 direct-go=3 direct-invalid=2 direct-concurrency=2", modes)
	}
	for _, feature := range []string{
		"sign-extension",
		"nontrapping-float-to-int",
		"multi-value",
		"reference-types",
		"bulk-memory",
		"simd",
		"branch-hinting",
	} {
		if coverage[feature] == 0 {
			t.Errorf("Regression core manifest has no %s tests", feature)
		}
	}

	root := filepath.Clean("../../tests/corpus/regressions/runtime/core")
	parsed, err := regressioncorpus.LoadManifest(filepath.Clean("../../tests/corpus/regressions/runtime/MANIFEST.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := regressioncorpus.ValidateCorpusTree(root, parsed); err != nil {
		t.Fatalf("Regression corpus tree: %v", err)
	}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "source.wast" {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		manifestPath := filepath.ToSlash(rel) + ".wast"
		if !seen[manifestPath] {
			t.Errorf("orphan Regression fixture source %q is not in MANIFEST.tsv", manifestPath)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRegressionUpstreamInventoryLedger(t *testing.T) {
	entries, err := regressioncorpus.LoadInventory(filepath.Clean("../../tests/corpus/regressions/runtime/UPSTREAM_INVENTORY.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	upstream := make([]string, len(entries))
	statusCounts := map[string]int{}
	for i, entry := range entries {
		upstream[i] = entry.Path
		statusCounts[entry.Status]++
	}
	parsed, err := regressioncorpus.LoadManifest(filepath.Clean("../../tests/corpus/regressions/runtime/MANIFEST.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := regressioncorpus.ValidateInventory(entries, parsed, upstream); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 324 || statusCounts[regressioncorpus.InventoryPorted] != 104 || statusCounts[regressioncorpus.InventoryExcluded] != 4 || statusCounts[regressioncorpus.InventoryOutOfScope] != 216 {
		t.Fatalf("Regression upstream inventory = total %d statuses %v, want total=324 ported=104 excluded=4 out-of-scope=216", len(entries), statusCounts)
	}
}

func TestRuntimeRegressionDirectArtifactLedger(t *testing.T) {
	entries, err := regressioncorpus.LoadDirectArtifacts(filepath.Clean("../../tests/corpus/regressions/runtime/DIRECT_ARTIFACTS.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	directModes := map[string]bool{
		regressioncorpus.ModeDirectGo:          true,
		regressioncorpus.ModeDirectInvalid:     true,
		regressioncorpus.ModeDirectConcurrency: true,
	}
	fixtureModes := map[string]string{}
	for _, fixture := range loadRegressionCoreManifest(t) {
		fixtureModes[fixture.path] = fixture.mode
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if !directModes[fixtureModes[entry.Path]] {
			t.Errorf("direct artifact ledger path %q is not a direct fixture", entry.Path)
		}
		dir := regressionCoreFixtureDir(entry.Path)
		sourceDigest, err := regressioncorpus.FileSHA256(filepath.Join(dir, "source.wast"))
		if err != nil {
			t.Fatal(err)
		}
		artifactDigest, err := regressioncorpus.DirectArtifactsSHA256(dir)
		if err != nil {
			t.Fatal(err)
		}
		if sourceDigest != entry.SourceSHA256 || artifactDigest != entry.ArtifactsSHA256 {
			t.Errorf("%s direct hashes = source %s artifacts %s, want %s and %s", entry.Path, sourceDigest, artifactDigest, entry.SourceSHA256, entry.ArtifactsSHA256)
		}
		seen[entry.Path] = true
	}
	for path, mode := range fixtureModes {
		if directModes[mode] && !seen[path] {
			t.Errorf("direct artifact ledger is missing %s", path)
		}
	}
}

func TestRuntimeRegressionPortCoreFixtureTreeDigest(t *testing.T) {
	root := filepath.Clean("../../tests/corpus/regressions/runtime/core")
	var paths []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	if len(paths) != 364 {
		t.Fatalf("Regression core fixture tree has %d files, want 364", len(paths))
	}

	h := sha256.New()
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	got := hex.EncodeToString(h.Sum(nil))
	want := loadRegressionProvenance(t).FixtureTreeSHA256
	if got != want {
		t.Fatalf("Regression core fixture tree digest = %s, want %s", got, want)
	}
}

func TestRuntimeRegressionPortCoreWastExecution(t *testing.T) {
	if childFixture := os.Getenv(regressionFixtureEnv); childFixture != "" {
		nonce := regressiontest.RequireProtocol(t)
		stats := runRegressionWastFixtureInProcess(t, childFixture)
		outcome, err := json.Marshal(regressionOutcomeFromStats(childFixture, nonce, stats))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", regressionFixtureOutcomeMarker, outcome)
		return
	}

	var total specExecStats
	for _, fixture := range loadRegressionCoreManifest(t) {
		if fixture.mode != "wast-json" {
			continue
		}
		fixture := fixture
		t.Run(strings.TrimSuffix(fixture.path, ".wast"), func(t *testing.T) {
			sf := loadRegressionWastCommands(t, fixture.path)
			expected := expectedRegressionFixtureStats(t, fixture.path, sf)
			stats := runRegressionWastFixtureChild(t, fixture.path)
			if stats.modulesFailed != 0 || stats.modulesSkipped != 0 || stats.assertionsFailed != 0 || stats.assertionsSkipped != 0 {
				t.Fatalf("Regression fixture stats = %+v, want no failures or skips", stats)
			}
			if stats.modulesPassed != expected.modulesPassed || stats.assertionsPassed != expected.assertionsPassed {
				t.Fatalf("Regression fixture accounting = modules %d assertions %d, want %d and %d from commands.json", stats.modulesPassed, stats.assertionsPassed, expected.modulesPassed, expected.assertionsPassed)
			}
			total.add(stats)
		})
	}
	if total.modulesPassed != 141 || total.assertionsPassed != 535 {
		t.Fatalf("Regression WAST totals = modules %d assertions %d, want 141 and 535", total.modulesPassed, total.assertionsPassed)
	}
}

func loadRegressionWastCommands(t *testing.T, fixture string) specExecFile {
	t.Helper()
	dir := regressionCoreFixtureDir(fixture)
	raw, err := os.ReadFile(filepath.Join(dir, "commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := regressioncorpus.ValidateWASTJSONFixture(dir); err != nil {
		t.Fatalf("validate %s command graph: %v", fixture, err)
	}
	var sf specExecFile
	if err := regressiontest.DecodeStrictJSON(raw, &sf); err != nil {
		t.Fatalf("decode %s commands strictly: %v", fixture, err)
	}
	return sf
}

func runRegressionWastFixtureInProcess(t *testing.T, fixture string) specExecStats {
	t.Helper()
	found := false
	for _, candidate := range loadRegressionCoreManifest(t) {
		if candidate.path == fixture && candidate.mode == "wast-json" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("unknown Regression wast-json fixture %q", fixture)
	}
	dir := regressionCoreFixtureDir(fixture)
	return runSpecExecFile(t, fixture, dir, loadRegressionWastCommands(t, fixture))
}

func runRegressionIsolatedPortTest(t *testing.T) bool {
	t.Helper()
	return regressiontest.RunIsolated(t, regressiontest.Timeout(t, 30*time.Second))
}

func runRegressionWastFixtureChild(t *testing.T, fixture string) specExecStats {
	t.Helper()
	timeout := regressiontest.Timeout(t, 20*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	nonce := regressiontest.NewNonce(t)
	args := []string{"-test.run=^TestRuntimeRegressionPortCoreWastExecution$", "-test.count=1"}
	args = append(args, regressiontest.CoverageArgs()...)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	regressiontest.PrepareCommand(cmd)
	cmd.Env = regressiontest.ChildEnvironment(map[string]string{
		regressionFixtureEnv:       fixture,
		regressiontest.ProtocolEnv: regressiontest.Protocol,
		regressiontest.NonceEnv:    nonce,
		"WAGO_BOUNDS":              regressiontest.ExpectedBounds,
	})
	capture := regressiontest.NewCapture(8<<10, regressionFixtureOutcomeMarker)
	cmd.Stdout, cmd.Stderr = capture, capture
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("Regression fixture exceeded %s deadline\n%s", timeout, capture.Output())
	}
	markers := capture.Markers()
	if err != nil {
		t.Fatalf("Regression fixture child failed: %v\n%s", err, capture.Output())
	}
	if len(markers) != 1 {
		t.Fatalf("Regression fixture child emitted %d outcomes, want exactly one\n%s", len(markers), capture.Output())
	}
	var outcome regressionFixtureOutcome
	if decodeErr := regressiontest.DecodeStrictJSON([]byte(markers[0]), &outcome); decodeErr != nil {
		t.Fatalf("decode Regression child outcome: %v\n%s", decodeErr, capture.Output())
	}
	if outcome.Protocol != regressiontest.Protocol || outcome.Fixture != fixture || outcome.Nonce != nonce {
		t.Fatalf("Regression fixture child outcome identity = protocol %q fixture %q nonce %q, want %q %q %q", outcome.Protocol, outcome.Fixture, outcome.Nonce, regressiontest.Protocol, fixture, nonce)
	}
	stats := outcome.stats()
	if stats.modulesFailed != 0 || stats.modulesSkipped != 0 || stats.assertionsFailed != 0 || stats.assertionsSkipped != 0 {
		t.Fatalf("Regression fixture child reported failures or skips: %+v\n%s", stats, capture.Output())
	}
	return stats
}

func expectedRegressionFixtureStats(t *testing.T, fixture string, sf specExecFile) specExecStats {
	t.Helper()
	var expected specExecStats
	for _, command := range sf.Commands {
		switch command.Type {
		case "module":
			expected.modulesPassed++
		case "assert_return", "action", "assert_trap", "assert_exhaustion", "assert_uninstantiable", "assert_unlinkable":
			expected.assertionsPassed++
		case "register":
			// Registration changes subsequent module resolution but is not itself
			// an execution assertion.
		default:
			t.Fatalf("%s commands.json contains unaccounted command type %q at line %d", fixture, command.Type, command.Line)
		}
	}
	return expected
}

func TestRuntimeRegressionPortBranchHints(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	in := instantiateRegressionCoreDirectFixture(t, "branch-hinting.wast", 0, nil)
	for _, export := range []string{"via_if", "via_br_if"} {
		for _, tc := range []struct {
			arg  int32
			want int32
		}{{0, 20}, {1, 10}, {7, 10}, {-3, 10}} {
			got, err := in.Invoke(export, wago.I32(tc.arg))
			if err != nil || len(got) != 1 || wago.AsI32(got[0]) != tc.want {
				t.Fatalf("%s(%d) = %v, %v; want %d", export, tc.arg, got, err, tc.want)
			}
		}
	}
}

// Regression ignores this malformed advisory section. Wago intentionally rejects
// malformed structured custom sections, so the applicable adaptation preserves
// the bytes while asserting Wago's documented strict-decode policy.
func TestRuntimeRegressionPortMalformedBranchHintIsRejected(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	data, err := os.ReadFile(filepath.Join(regressionCoreFixtureDir("branch-hinting-invalid.wast"), "module.0.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := wago.Compile(nil, data)
	if compiled != nil {
		_ = compiled.Close()
	}
	if err == nil {
		t.Fatal("malformed metadata.code.branch_hint section compiled successfully")
	}
	if !strings.Contains(err.Error(), "invalid section") {
		t.Fatalf("malformed branch-hint error = %v", err)
	}
}

func TestRuntimeRegressionPortMalformedTrailingInstructions(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	data, err := os.ReadFile(filepath.Join(regressionCoreFixtureDir("no-panic-on-invalid.wast"), "module.0.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := wago.Compile(nil, data)
	if compiled != nil {
		_ = compiled.Close()
		t.Fatal("malformed module with instructions after the function end compiled")
	}
	if err == nil {
		t.Fatal("malformed module with instructions after the function end was accepted")
	}
}

func TestRuntimeRegressionPortConcurrentInstanceDropOrder(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	firstCode := compileRegressionCoreDirectFixture(t, "pooling-drop-out-of-order.wast", 0)
	defer firstCode.Close()
	threadCode := compileRegressionCoreDirectFixture(t, "pooling-drop-out-of-order.wast", 1)
	defer threadCode.Close()

	for i := 0; i < 32; i++ {
		first, err := wago.Instantiate(firstCode, wago.InstantiateOptions{})
		if err != nil {
			t.Fatalf("iteration %d instantiate first module: %v", i, err)
		}
		assertRegressionResult(t, first, "load", []uint64{42})

		done := make(chan error, 1)
		go func() {
			in, err := wago.Instantiate(threadCode, wago.InstantiateOptions{})
			if err == nil {
				err = in.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				_ = first.Close()
				t.Fatalf("iteration %d threaded instantiate/drop: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			_ = first.Close()
			t.Fatalf("iteration %d threaded instantiate/drop timed out", i)
		}
		if err := first.Close(); err != nil {
			t.Fatalf("iteration %d close first module after threaded drop: %v", i, err)
		}
	}
}

func TestRuntimeRegressionPortReferenceTypesBasic(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	in := instantiateRegressionCoreDirectFixture(t, "winch/ref-types-basic.wast", 0, nil)

	assertRegressionResult(t, in, "null-is-null", []uint64{1})
	assertRegressionResult(t, in, "func-is-not-null", []uint64{0})
	assertRegressionResult(t, in, "call-indirect-0", []uint64{42})
	assertRegressionResult(t, in, "call-indirect-1", []uint64{7})
	assertRegressionTrapCode(t, in, "call-indirect-null", wago.TrapIndirectOutOfBounds)

	f0 := assertRegressionSingleResult(t, in, "select-funcref", wago.I32(1))
	f1 := assertRegressionSingleResult(t, in, "select-funcref", wago.I32(0))
	if f0 == 0 || f1 == 0 || f0 == f1 {
		t.Fatalf("selected function identities = %#x/%#x, want distinct non-null refs", f0, f1)
	}
	assertRegressionResult(t, in, "select-null-first", []uint64{0}, wago.I32(1))
	assertRegressionResult(t, in, "select-null-first", []uint64{f1}, wago.I32(0))

	assertRegressionResult(t, in, "set-and-call", []uint64{42})
	assertRegressionResult(t, in, "table-get", []uint64{f0}, wago.I32(0))
	assertRegressionResult(t, in, "table-get", []uint64{f1}, wago.I32(1))
	assertRegressionResult(t, in, "table-get", []uint64{0}, wago.I32(2))
	assertRegressionTrapCode(t, in, "table-get", wago.TrapTableOutOfBounds, wago.I32(10))

	assertRegressionResult(t, in, "table-set-null", nil, wago.I32(0))
	assertRegressionResult(t, in, "table-get", []uint64{0}, wago.I32(0))
	assertRegressionResult(t, in, "table-set-ref", nil, wago.I32(0))
	assertRegressionResult(t, in, "table-get", []uint64{f0}, wago.I32(0))
	assertRegressionTrapCode(t, in, "table-set-null", wago.TrapTableOutOfBounds, wago.I32(10))

	assertRegressionResult(t, in, "table-size", []uint64{10})
	assertRegressionResult(t, in, "table-grow", []uint64{10}, wago.I32(5))
	assertRegressionResult(t, in, "table-size", []uint64{15})
}

func TestRuntimeRegressionPortTableFill(t *testing.T) {
	if runRegressionIsolatedPortTest(t) {
		return
	}
	in := instantiateRegressionCoreDirectFixture(t, "winch/table_fill.wast", 0, nil)
	get := func(index int32) uint64 {
		t.Helper()
		return assertRegressionSingleResult(t, in, "get", wago.I32(index))
	}
	fill := func(offset, source, count int32) {
		t.Helper()
		assertRegressionResult(t, in, "fill", nil, wago.I32(offset), wago.I32(source), wago.I32(count))
	}

	for i := int32(1); i <= 5; i++ {
		if got := get(i); got != 0 {
			t.Fatalf("initial table[%d] = %#x, want null", i, got)
		}
	}
	fill(2, 0, 3)
	if got := get(1); got != 0 {
		t.Fatalf("table[1] = %#x, want null", got)
	}
	f0 := get(2)
	if f0 == 0 || get(3) != f0 || get(4) != f0 || get(5) != 0 {
		t.Fatal("first table.fill did not write one exact function identity to [2,5)")
	}

	fill(4, 1, 2)
	f1 := get(4)
	if f1 == 0 || f1 == f0 || get(3) != f0 || get(5) != f1 || get(6) != 0 {
		t.Fatal("second table.fill did not preserve f0 and write a distinct f1")
	}
	fill(4, 2, 0)
	if get(3) != f0 || get(4) != f1 || get(5) != f1 {
		t.Fatal("zero-length table.fill mutated the table")
	}

	fill(8, 0, 2)
	if get(7) != 0 || get(8) != f0 || get(9) != f0 {
		t.Fatal("table.fill at the upper boundary produced the wrong entries")
	}
	fill(9, 2, 1)
	f2 := get(9)
	if get(8) != f0 || f2 == 0 || f2 == f0 || f2 == f1 {
		t.Fatal("table.fill did not preserve f0 and write a distinct f2")
	}
	fill(10, 1, 0)
	if get(9) != f2 {
		t.Fatal("zero-length fill at table.size mutated the final entry")
	}
	assertRegressionTrapCode(t, in, "fill", wago.TrapTableOutOfBounds, wago.I32(8), wago.I32(0), wago.I32(3))

	t.Run("imported and local tables", func(t *testing.T) {
		rt := wago.NewRuntime()
		t.Cleanup(func() { _ = rt.Close() })
		provider := instantiateRegressionCoreRuntimeFixture(t, rt, "winch/table_fill.wast", 1, nil)
		table, err := provider.ExportedTable("t")
		if err != nil {
			t.Fatal(err)
		}
		consumer := instantiateRegressionCoreRuntimeFixture(t, rt, "winch/table_fill.wast", 2, testWagoImports("t.t", table))

		assertRegressionResult(t, consumer, "fill1", nil, wago.I32(0), 0, wago.I32(0))
		assertRegressionResult(t, consumer, "fill1", nil, wago.I32(0), 0, wago.I32(1))
		assertRegressionResult(t, consumer, "fill1", nil, wago.I32(1), 0, wago.I32(0))
		assertRegressionTrapCode(t, consumer, "fill1", wago.TrapTableOutOfBounds, wago.I32(2), 0, wago.I32(0))

		for _, args := range [][3]int32{{0, 0, 0}, {0, 0, 1}, {0, 0, 2}, {1, 0, 0}, {1, 0, 1}, {2, 0, 0}} {
			assertRegressionResult(t, consumer, "fill2", nil, wago.I32(args[0]), 0, wago.I32(args[2]))
		}
		assertRegressionTrapCode(t, consumer, "fill2", wago.TrapTableOutOfBounds, wago.I32(3), 0, wago.I32(0))
	})
}

func loadRegressionProvenance(t *testing.T) regressionProvenance {
	t.Helper()
	provenance, err := regressioncorpus.LoadProvenance(filepath.Clean("../../tests/corpus/regressions/runtime/PROVENANCE.json"))
	if err != nil {
		t.Fatal(err)
	}
	return provenance
}

func loadRegressionCoreManifest(t *testing.T) []regressionCoreFixture {
	t.Helper()
	parsed, err := regressioncorpus.LoadManifest(filepath.Clean("../../tests/corpus/regressions/runtime/MANIFEST.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := regressioncorpus.ValidateProvenanceFixtureSets(loadRegressionProvenance(t), parsed); err != nil {
		t.Fatal(err)
	}
	fixtures := make([]regressionCoreFixture, len(parsed))
	for i, fixture := range parsed {
		fixtures[i] = regressionCoreFixture{path: fixture.Path, coverage: fixture.Coverage, mode: fixture.Mode}
	}
	return fixtures
}

func regressionCoreFixtureDir(path string) string {
	return filepath.Clean(filepath.Join("../../tests/corpus/regressions/runtime/core", strings.TrimSuffix(path, ".wast")))
}

func compileRegressionCoreDirectFixture(t *testing.T, path string, module int) *wago.Compiled {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(regressionCoreFixtureDir(path), "module."+strconv.Itoa(module)+".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := wago.Compile(nil, data)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func instantiateRegressionCoreDirectFixture(t *testing.T, path string, module int, imports *wago.Imports) *wago.Instance {
	t.Helper()
	compiled := compileRegressionCoreDirectFixture(t, path, module)
	t.Cleanup(func() { _ = compiled.Close() })
	in, err := wago.Instantiate(compiled, wago.InstantiateOptions{Imports: imports})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	return in
}

func instantiateRegressionCoreRuntimeFixture(t *testing.T, rt *wago.Runtime, path string, module int, imports *wago.Imports) *wago.Instance {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(regressionCoreFixtureDir(path), "module."+strconv.Itoa(module)+".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := rt.Compile(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mod.Compiled().Close() })
	in, err := rt.Instantiate(context.Background(), mod, wago.WithImports(imports))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	return in
}

func assertRegressionSingleResult(t *testing.T, in *wago.Instance, export string, args ...uint64) uint64 {
	t.Helper()
	got, err := in.Invoke(export, args...)
	if err != nil || len(got) != 1 {
		t.Fatalf("%s%v = %v, %v; want one result", export, args, got, err)
	}
	return got[0]
}

func assertRegressionResult(t *testing.T, in *wago.Instance, export string, want []uint64, args ...uint64) {
	t.Helper()
	got, err := in.Invoke(export, args...)
	if err != nil {
		t.Fatalf("%s%v: %v", export, args, err)
	}
	if len(got) != len(want) {
		t.Fatalf("%s%v returned %v, want %v", export, args, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s%v result[%d] = %#x, want %#x", export, args, i, got[i], want[i])
		}
	}
}

func assertRegressionTrapCode(t *testing.T, in *wago.Instance, export string, want wago.TrapCode, args ...uint64) {
	t.Helper()
	got, err := in.Invoke(export, args...)
	if err == nil {
		t.Fatalf("%s%v returned %v, want %s", export, args, got, want)
	}
	var trap *wago.TrapError
	if !errors.As(err, &trap) {
		t.Fatalf("%s%v returned non-trap error %v, want %s", export, args, err, want)
	}
	if trap.Code != want {
		t.Fatalf("%s%v trapped with %s, want %s", export, args, trap.Code, want)
	}
}

// TestRegressionGlobalCellCacheEvictionUnderStorePressure exercises a call-free
// function that fills the GP pinned-local pool up to the transient register
// floor, caches a mutable global cell pointer in f.pinned, and then performs an
// explicit bounds-checked i64.store whose lowering needs all 4 transient GP
// registers (value, effective address, end-offset, memory byte length). Before
// the fix, arm64 failed with:
// "no GP register available after applying the transient register floor".
func TestRegressionGlobalCellCacheEvictionUnderStorePressure(t *testing.T) {
	// Build minimal Wasm module:
	// (module
	//   (memory 1)
	//   (global (mut i32) (i32.const 512))
	//   (func (export "run") (param i32) (result i64)
	//     (local i32 x 24)
	//     ;; Populate globalCellReg cache (not value-pinned since accessed outside loop)
	//     (global.set 0 (i32.add (global.get 0) (i32.const -64)))
	//     ;; Computed address + computed i64 value -> i64.store offset=269 (needs 4 transient GPs)
	//     (i64.store offset=269
	//       (i32.add (global.get 0) (i32.const 19))
	//       (i64.xor (i64.const 0x1122334455667788) (i64.const 0x0102030405060708)))
	//     ;; Touch all 24 i32 locals inside a loop so assignPinnedLocals fills gpPinLimit (19 GP pins)
	//     (loop
	//       (local.set 1..24 ...)
	//       (br_if 0 (local.tee 0 (i32.sub (local.get 0) (i32.const 1))))
	//     )
	//     ;; Re-read global 0 (verifies globalCellReg re-derives cleanly after eviction)
	//     ;; and return loaded i64 + i64(global.get 0)
	//     (i64.add
	//       (i64.load offset=269 (i32.add (global.get 0) (i32.const 19)))
	//       (i64.extend_i32_u (global.get 0)))
	//   )
	// )
	sleb64 := func(v int64) []byte {
		var out []byte
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
				out = append(out, b)
				return out
			}
			out = append(out, b|0x80)
		}
	}

	var body []byte
	// 1 local decl run: 24 x i32 (locals 1..24; param 0 is i32)
	body = append(body, 0x01, 24, 0x7f)
	// global.set 0 (i32.add (global.get 0) (i32.const -64))
	body = append(body, 0x23, 0x00, 0x41, 0x40, 0x6a, 0x24, 0x00)
	// addr = i32.add (global.get 0) (i32.const 19)
	body = append(body, 0x23, 0x00, 0x41, 19, 0x6a)
	// val = i64.xor (i64.const 0x1122334455667788) (i64.const 0x0102030405060708)
	body = append(body, 0x42)
	body = append(body, sleb64(0x1122334455667788)...)
	body = append(body, 0x42)
	body = append(body, sleb64(0x0102030405060708)...)
	body = append(body, 0x85) // i64.xor
	// i64.store align=3 offset=269 (0x8d 0x02)
	body = append(body, 0x37, 0x03, 0x8d, 0x02)
	// loop touching all 24 i32 locals so they get hotness scores > 0
	body = append(body, 0x03, 0x40) // loop void
	for l := byte(1); l <= 24; l++ {
		// local.set l (i32.add (local.get l) (i32.const 1))
		body = append(body, 0x20, l, 0x41, 0x01, 0x6a, 0x21, l)
	}
	// local.tee 0 (i32.sub (local.get 0) (i32.const 1)); br_if 0
	body = append(body, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x0d, 0x00)
	body = append(body, 0x0b) // end loop
	// i64.load align=3 offset=269 (i32.add (global.get 0) (i32.const 19))
	body = append(body, 0x23, 0x00, 0x41, 19, 0x6a, 0x29, 0x03, 0x8d, 0x02)
	// i64.extend_i32_u (global.get 0)
	body = append(body, 0x23, 0x00, 0xad)
	// i64.add
	body = append(body, 0x7c)
	body = append(body, 0x0b) // end func

	uleb := func(n int) []byte {
		var out []byte
		for {
			b := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				b |= 0x80
			}
			out = append(out, b)
			if n == 0 {
				break
			}
		}
		return out
	}
	section := func(id byte, payload []byte) []byte {
		out := []byte{id}
		out = append(out, uleb(len(payload))...)
		return append(out, payload...)
	}

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	// Type section: 1 func (i32) -> (i64)
	mod = append(mod, section(1, []byte{0x01, 0x60, 0x01, 0x7f, 0x01, 0x7e})...)
	// Function section: 1 func of type 0
	mod = append(mod, section(3, []byte{0x01, 0x00})...)
	// Memory section: 1 memory, min=1 page
	mod = append(mod, section(5, []byte{0x01, 0x00, 0x01})...)
	// Global section: 1 mut i32 = 512 (sleb: 0x80, 0x04)
	mod = append(mod, section(6, []byte{0x01, 0x7f, 0x01, 0x41, 0x80, 0x04, 0x0b})...)
	// Export section: "run" -> func 0
	mod = append(mod, section(7, []byte{0x01, 0x03, 'r', 'u', 'n', 0x00, 0x00})...)
	// Code section: 1 body
	var codePayload []byte
	codePayload = append(codePayload, 0x01)
	codePayload = append(codePayload, uleb(len(body))...)
	codePayload = append(codePayload, body...)
	mod = append(mod, section(10, codePayload)...)

	rt := wago.NewRuntime()
	t.Cleanup(func() { _ = rt.Close() })

	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	t.Cleanup(func() { _ = compiled.Compiled().Close() })

	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("instantiate failed: %v", err)
	}
	t.Cleanup(func() { _ = inst.Close() })

	const want uint64 = (0x1122334455667788 ^ 0x0102030405060708) + (512 - 64)
	assertRegressionResult(t, inst, "run", []uint64{want}, 4)
}

// TestRegressionWideLocalPackedStatesMerge exercises call-making functions with
// >64 locals (and >256 locals) where assignPinnedLocals pins hot integer locals
// via wideReuseScore and a control-flow merge calls packLocalStates /
// convergeEdgeToWithDead. Before the fix, arm64 panicked with:
// "runtime error: index out of range [2] with length 2".
func TestRegressionWideLocalPackedStatesMerge(t *testing.T) {
	uleb := func(n int) []byte {
		var out []byte
		for {
			b := byte(n & 0x7f)
			n >>= 7
			if n != 0 {
				b |= 0x80
			}
			out = append(out, b)
			if n == 0 {
				break
			}
		}
		return out
	}
	section := func(id byte, payload []byte) []byte {
		out := []byte{id}
		out = append(out, uleb(len(payload))...)
		return append(out, payload...)
	}

	buildWideFunc := func(numBodyLocals int) []byte {
		var b []byte
		// 1 local decl run: numBodyLocals x i32 (param 0 is i32)
		b = append(b, 0x01)
		b = append(b, uleb(numBodyLocals)...)
		b = append(b, 0x7f)
		// local 1 = param 0
		b = append(b, 0x20, 0x00, 0x21, 0x01)
		// block { loop {
		//   local 2 = call 0(local 1)
		//   local 1 = local 2 + 1
		//   local 0 = local 0 - 1
		//   br_if 1 (i32.eqz (local 0))
		//   br 0
		// } }
		b = append(b, 0x02, 0x40) // block
		b = append(b, 0x03, 0x40) // loop
		// Repeat uses of local 1 and local 2 so wideReuseScore pins them
		b = append(b, 0x20, 0x01, 0x10, 0x00, 0x21, 0x02) // local.set 2 (call 0 (local.get 1))
		b = append(b, 0x20, 0x02, 0x20, 0x01, 0x6a, 0x21, 0x01)
		b = append(b, 0x20, 0x01, 0x41, 0x01, 0x6a, 0x21, 0x01)
		b = append(b, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x22, 0x00, 0x45, 0x0d, 0x01)
		b = append(b, 0x0c, 0x00)
		b = append(b, 0x0b, 0x0b)       // end loop, end block
		b = append(b, 0x20, 0x01, 0x0b) // return local 1
		return b
	}

	// Func 0: callee (i32) -> (i32): return param0 + 3
	callee := []byte{0x00, 0x20, 0x00, 0x41, 0x03, 0x6a, 0x0b}
	wide72 := buildWideFunc(72)
	wide300 := buildWideFunc(300)

	var mod []byte
	mod = append(mod, 0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)
	// Type 0: (i32) -> (i32)
	mod = append(mod, section(1, []byte{0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f})...)
	// 3 funcs all type 0
	mod = append(mod, section(3, []byte{0x03, 0x00, 0x00, 0x00})...)
	// Exports: "wide72" -> func 1, "wide300" -> func 2
	var expPayload []byte
	expPayload = append(expPayload, 0x02)
	expPayload = append(expPayload, 6)
	expPayload = append(expPayload, "wide72"...)
	expPayload = append(expPayload, 0x00, 0x01)
	expPayload = append(expPayload, 7)
	expPayload = append(expPayload, "wide300"...)
	expPayload = append(expPayload, 0x00, 0x02)
	mod = append(mod, section(7, expPayload)...)
	// Code section
	var codePayload []byte
	codePayload = append(codePayload, 0x03)
	for _, fnBody := range [][]byte{callee, wide72, wide300} {
		codePayload = append(codePayload, uleb(len(fnBody))...)
		codePayload = append(codePayload, fnBody...)
	}
	mod = append(mod, section(10, codePayload)...)

	rt := wago.NewRuntime()
	t.Cleanup(func() { _ = rt.Close() })

	compiled, err := rt.Compile(mod)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	t.Cleanup(func() { _ = compiled.Compiled().Close() })

	inst, err := rt.Instantiate(context.Background(), compiled)
	if err != nil {
		t.Fatalf("instantiate failed: %v", err)
	}
	t.Cleanup(func() { _ = inst.Close() })

	// Recurrence: start x=4; each step x = (x + 3) + x + 1 = 2*x + 4
	// 4 -> 12 -> 28 -> 60 -> 124
	assertRegressionResult(t, inst, "wide72", []uint64{124}, 4)
	assertRegressionResult(t, inst, "wide300", []uint64{124}, 4)
}
