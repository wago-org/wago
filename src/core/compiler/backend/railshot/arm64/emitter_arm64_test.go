package arm64

import "testing"

// useRailshotEmitter selects the emitter whose instructions and counters these tests assert.
func useRailshotEmitter(t *testing.T) {
	t.Helper()
	previous := sharedScalarEnabled
	sharedScalarEnabled = false
	t.Cleanup(func() { sharedScalarEnabled = previous })
}
