//go:build cgo

package fsmeta

import (
	"testing"
	"time"
)

func TestMetadataGateOneHolder(t *testing.T) {
	metaConfigure(0, 30000, 200)
	if metaEnter() != 0 {
		t.Fatal("first enter failed")
	}
	started := time.Now()
	rc := metaEnter()
	elapsed := time.Since(started)
	if rc != -1 {
		t.Fatalf("second enter = %d, want EAGAIN failure", rc)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("second enter returned in %s, before the acquire budget", elapsed)
	}
	metaLeave()
	if metaEnter() != 0 {
		t.Fatal("enter after release failed")
	}
	metaLeave()
	if metaHeld() != 0 {
		t.Fatal("gate still held")
	}
}

func TestMetadataGateDisabledDoesNotWait(t *testing.T) {
	metaConfigure(1, 30000, 5000)
	if metaEnter() != 0 || metaEnter() != 0 {
		t.Fatal("disabled gate blocked")
	}
	metaConfigure(0, 30000, 200)
}

func TestMetadataWatchdogFiresAndReleasesWaiters(t *testing.T) {
	metaConfigure(0, 200, 5000)
	metaStartTestWatchdog()
	if metaEnter() != 0 {
		t.Fatal("enter failed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for metaOverdue() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("watchdog did not notice the held gate")
		}
		time.Sleep(20 * time.Millisecond)
	}
	started := time.Now()
	if metaEnter() != 0 {
		t.Fatal("enter after watchdog did not proceed")
	}
	if time.Since(started) > time.Second {
		t.Fatal("enter after watchdog waited out the acquire budget")
	}
	metaLeave()
	metaConfigure(0, 30000, 200)
}
