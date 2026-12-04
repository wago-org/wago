//go:build arm64 && darwin && tinygo

package shared

import (
	"os"
	"testing"
)

func TestTinyGoLSEMatchesDarwinHost(t *testing.T) {
	// TinyGo cannot launch sysctl from the test binary. Supply its output
	// from the host shell when qualifying the feature probe.
	want := os.Getenv("WAGO_TEST_ARM64_LSE")
	if want != "0" && want != "1" {
		t.Skip("set WAGO_TEST_ARM64_LSE to the host sysctl value")
	}
	if got := ARM64SupportsLSE(); got != (want == "1") {
		t.Fatalf("LSE support=%t, host sysctl=%s", got, want)
	}
}
