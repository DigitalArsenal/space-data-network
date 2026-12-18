package format4

import (
	"os"
	"sync"
	"testing"
)

// reviewAOT is one compiled-engine cache folder for this test process,
// removed by TestMain: the engine compiles once for the tests here, and
// nothing is read from or left in the user's cache. The artifact's file name
// carries the engine's sha256 and the runtime's compile settings
// (flatsqlrt.ThreadedAOTPath), so two engines never share an entry.
var reviewAOT struct {
	once sync.Once
	dir  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if reviewAOT.dir != "" {
		os.RemoveAll(reviewAOT.dir)
	}
	os.Exit(code)
}
