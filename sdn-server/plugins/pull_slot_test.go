package plugins

import (
	"testing"
	"time"
)

func TestPullSlotsOneAtATime(t *testing.T) {
	t.Setenv("SDN_MODULE_PULL_CONCURRENCY", "1")
	pullMu.Lock()
	pullSem = nil
	pullMu.Unlock()

	release := acquirePullSlot("pull")
	got := make(chan struct{})
	go func() {
		releaseNext := acquirePullSlot("pull")
		close(got)
		releaseNext()
	}()
	select {
	case <-got:
		t.Fatal("second pull did not wait for the slot")
	case <-time.After(80 * time.Millisecond):
	}
	release()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("second pull did not start after the slot was released")
	}
}

func TestConfigureDoesNotTakeAPullSlot(t *testing.T) {
	t.Setenv("SDN_MODULE_PULL_CONCURRENCY", "1")
	pullMu.Lock()
	pullSem = nil
	pullMu.Unlock()
	release := acquirePullSlot("pull")
	defer release()
	done := make(chan struct{})
	go func() {
		acquirePullSlot("configure")()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a non-pull method waited on the pull slots")
	}
}
