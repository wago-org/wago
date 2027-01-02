package switchcmd

import (
	"testing"

	"github.com/wago-org/wago/cli/internal/command"
)

type testEnvironment struct {
	called                  bool
	version, profile, build string
}

func (e *testEnvironment) Switch(version, profile, build string) {
	e.called = true
	e.version, e.profile, e.build = version, profile, build
}

func TestRunDelegatesInteractiveSelectionWhenVersionIsOmitted(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(nil, nil, nil))
	if !environment.called || environment.version != "" {
		t.Fatalf("switch = %v %q", environment.called, environment.version)
	}
}

func TestRunForwardsSelection(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(
		[]string{"canary"},
		map[string]string{"profile": "standard", "build": "normal"},
		nil,
	))
	if environment.version != "canary" ||
		environment.profile != "standard" ||
		environment.build != "normal" {
		t.Fatalf("selection = %q/%s/%s", environment.version, environment.profile, environment.build)
	}
}
