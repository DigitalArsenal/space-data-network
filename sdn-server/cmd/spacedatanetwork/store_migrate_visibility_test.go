package main

import (
	"sync"
)

// visibilityAOT is one compiled-engine cache folder for this test process,
// removed by TestMain: the engine compiles once for the tests here, and
// nothing is read from or left in the user's cache. The artifact's file name
// carries the engine's sha256 and the runtime's compile settings
// (flatsqlrt.ThreadedAOTPath), so two engines never share an entry.
var visibilityAOT struct {
	once sync.Once
	dir  string
	err  error
}
