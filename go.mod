module github.com/wago-org/wago

go 1.22

require (
	github.com/JairusSW/gape v0.1.0
	golang.org/x/sys v0.30.0
)

require github.com/klauspost/compress v1.18.0 // indirect

// Local development checkout for gape until github.com/JairusSW/gape is published.
replace github.com/JairusSW/gape => ../../Go/gape

retract (
	// Canary tags are discontinued. Use commit hashes for development builds.
	// Includes the one-time cleanup version carrying these retractions.
	[v0.1.0-canary, v0.1.0-canary.retracted]

	// Temporary test release; not intended for use.
	v0.0.0-test.1
)
