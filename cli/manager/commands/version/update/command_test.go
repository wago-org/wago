package update

import (
	"testing"

	"github.com/wago-org/wago/cli/internal/command"
)

type testEnvironment struct {
	args           []string
	beta, canary   bool
	force          bool
	profile, build string
	use            string
}

func (e *testEnvironment) UpdateVersion(args []string, beta, canary, force bool, profile, build, use string) {
	e.args = append([]string(nil), args...)
	e.beta, e.canary = beta, canary
	e.force = force
	e.profile, e.build = profile, build
	e.use = use
}

func TestRunDelegatesInteractiveSelectionWhenTargetIsOmitted(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(nil, nil, nil))
	if len(environment.args) != 0 {
		t.Fatalf("args = %#v", environment.args)
	}
}

func TestRunForwardsOptions(t *testing.T) {
	environment := &testEnvironment{}
	Command(environment).Run(command.NewContext(
		nil,
		map[string]string{"profile": "standard", "build": "normal"},
		map[string]bool{"canary": true, "force": true},
	))
	if len(environment.args) != 0 || environment.beta || !environment.canary || !environment.force ||
		environment.profile != "standard" || environment.build != "normal" {
		t.Fatalf("update = %#v", environment)
	}
}
