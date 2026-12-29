package main

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSuiteRegexIncludesPublishedBoundaryBenchmarks(t *testing.T) {
	re := regexp.MustCompile(suiteRegex)
	for _, name := range []string{
		"BenchmarkExecCallOverhead_wago",
		"BenchmarkExecCallOverhead_wazero",
		"BenchmarkExecTypedCall_wago",
		"BenchmarkExecInstanceCall_wago",
		"BenchmarkExecHostCallback_wago",
		"BenchmarkExecHostCallbackInstance_wago",
		"BenchmarkExecHostCallbackInstanceF64_wago",
		"BenchmarkExecHostCallbackInstanceAlternatingF64_wago",
		"BenchmarkExecHostCallbackResolvedF64_wago",
		"BenchmarkExecHostRoundtrip_wago",
		"BenchmarkExecHostRoundtrip_wazero",
	} {
		if !re.MatchString(name) {
			t.Errorf("suiteRegex does not match %s", name)
		}
	}
	if re.MatchString("BenchmarkExecGlobalGet_wago") {
		t.Fatal("suiteRegex unexpectedly includes an unpublished microbenchmark")
	}
}

func TestParseRunAcceptsOptionalProcessorSuffix(t *testing.T) {
	const input = `goos: linux
goarch: amd64
cpu: test cpu
BenchmarkDecode/tiny          10  100 ns/op  20 B/op  3 allocs/op  96 code-B
BenchmarkDecode/tiny          10  120 ns/op  24 B/op  5 allocs/op  104 code-B
BenchmarkExec/tiny.add-16     20   30 ns/op   0 B/op  0 allocs/op
`
	run := parseRun(input)
	if run.Goos != "linux" || run.Goarch != "amd64" || run.CPU != "test cpu" {
		t.Fatalf("headers = %q/%q/%q", run.Goos, run.Goarch, run.CPU)
	}
	decode, ok := run.Metrics["Decode/tiny"]
	if !ok {
		t.Fatal("missing suffix-free Decode/tiny metric")
	}
	if decode.Ns != 110 || decode.Bytes != 22 || decode.Allocs != 4 || decode.CodeBytes != 100 {
		t.Fatalf("Decode/tiny = %+v", decode)
	}
	exec, ok := run.Metrics["Exec/tiny.add"]
	if !ok {
		t.Fatal("missing suffixed Exec/tiny.add metric")
	}
	if exec.Ns != 30 || exec.Bytes != 0 || exec.Allocs != 0 {
		t.Fatalf("Exec/tiny.add = %+v", exec)
	}
}

func TestParseRunDropsContainerWithChildrenWithoutProcessorSuffix(t *testing.T) {
	const input = `BenchmarkDecode       1  1 ns/op  0 B/op  0 allocs/op
BenchmarkDecode/tiny  1  2 ns/op  3 B/op  4 allocs/op
`
	run := parseRun(input)
	if _, ok := run.Metrics["Decode"]; ok {
		t.Fatal("container metric was retained")
	}
	if got, ok := run.Metrics["Decode/tiny"]; !ok || got.Ns != 2 {
		t.Fatalf("Decode/tiny = %+v, present=%v", got, ok)
	}
}

func TestPublishRunEmptyMetricsPreservesExistingArtifacts(t *testing.T) {
	dir := t.TempDir()
	benchPath := filepath.Join(dir, "bench.json")
	historyPath := filepath.Join(dir, "history.json")
	stampFile := filepath.Join(dir, ".bench-stamp")
	if err := os.WriteFile(benchPath, []byte("keep-bench\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(historyPath, []byte("keep-history\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stampFile, []byte("keep-stamp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, err := publishRun(Run{Version: "v0", Commit: "1234567", Date: ""}, dir, historyPath, stampFile, false)
	if err != nil || updated {
		t.Fatalf("publishRun(empty) = (%v, %v), want (false, nil)", updated, err)
	}
	for path, want := range map[string]string{
		benchPath:   "keep-bench\n",
		historyPath: "keep-history\n",
		stampFile:   "keep-stamp\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q (%v), want %q", path, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "charts")); !os.IsNotExist(err) {
		t.Fatalf("charts dir should not be created on empty run, err=%v", err)
	}
}

func TestLoadHistoryReturnsErrorOnCorruptJSON(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	if hist, err := loadHistory(missing); err != nil || len(hist.Runs) != 0 {
		t.Fatalf("loadHistory(missing) = (%+v, %v), want empty nil", hist, err)
	}
	corrupt := filepath.Join(dir, "history.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHistory(corrupt); err == nil {
		t.Fatal("loadHistory(corrupt) succeeded, want error")
	}
}

func TestShortDateAndCommitNormalization(t *testing.T) {
	if got := shortDate(""); got != "" {
		t.Fatalf("shortDate(\"\") = %q", got)
	}
	if got := shortDate("2026-12"); got != "2026-12" {
		t.Fatalf("shortDate(\"2026-12\") = %q", got)
	}
	if got := shortDate("2026-12-27T10:00:00Z"); got != "2026-12-27" {
		t.Fatalf("shortDate(full) = %q", got)
	}
	dir := t.TempDir()
	stampFile := filepath.Join(dir, ".bench-stamp")
	run := Run{
		Version: "test",
		Commit:  short("0123456789abcdef"),
		Date:    "",
		Metrics: map[string]Metric{"Decode/tiny": {Ns: 42}},
	}
	if run.Commit != "0123456" {
		t.Fatalf("short commit = %q, want 0123456", run.Commit)
	}
	updated, err := publishRun(run, dir, "", stampFile, false)
	if err != nil || !updated {
		t.Fatalf("publishRun with empty date failed: updated=%v err=%v", updated, err)
	}
}

func TestBoundsAndGridLogTerminateOnExtremeAndInfiniteValues(t *testing.T) {
	lo, hi := bounds([]float64{1e308, math.Inf(1), math.NaN(), 0, -5})
	if math.IsInf(lo, 0) || math.IsNaN(lo) || math.IsInf(hi, 0) || math.IsNaN(hi) || !(lo > 0) || !(hi > lo) {
		t.Fatalf("bounds returned invalid range [%v, %v]", lo, hi)
	}
	var b strings.Builder
	gridLog(&b, lo, hi, 48, 300)
	if b.Len() == 0 {
		t.Fatal("gridLog emitted no gridlines for valid extreme bounds")
	}
	// Direct call with +Inf/0/NaN must return cleanly without looping.
	for _, tc := range [][2]float64{
		{1, math.Inf(1)},
		{0, 10},
		{math.NaN(), 10},
		{1, math.NaN()},
		{1e308, 1e308},
	} {
		var out strings.Builder
		gridLog(&out, tc[0], tc[1], 48, 300)
	}
}
