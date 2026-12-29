package inspect

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestPackageArgumentIsOptionalForInteractiveSelection(t *testing.T) {
	if got := Command().Args; got != "[plugin-id]" {
		t.Fatalf("inspect args = %q", got)
	}
}

func TestPluginInspectJSONWithoutIDReturnsUsageError(t *testing.T) {
	if os.Getenv("WAGO_TEST_INSPECT_JSON_HELPER") == "1" {
		Command().Dispatch("wago plugin inspect", []string{"--json"})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPluginInspectJSONWithoutIDReturnsUsageError$")
	cmd.Env = append(os.Environ(), "WAGO_TEST_INSPECT_JSON_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("plugin inspect --json without ID exited 0; output = %q", out)
	}
	if strings.Contains(string(out), "Cancelled.") {
		t.Fatalf("plugin inspect --json printed human Cancelled message: %q", out)
	}
	if !strings.Contains(string(out), "--json requires [plugin-id]") {
		t.Fatalf("unexpected diagnostic output: %q", out)
	}
}
