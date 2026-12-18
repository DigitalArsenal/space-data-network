package trust

import (
	"testing"
)

func newFixtureService(t *testing.T) *Service {
	t.Helper()
	s := NewService(fixtureGraph(t), fixtureFunds())
	s.nowMs = func() int64 { return 12345 }
	s.TrackEvaluator("eve")
	return s
}
