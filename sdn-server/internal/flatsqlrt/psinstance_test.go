package flatsqlrt

// Partition-store instance substrate tests (design §18 T5, A21-A24, A29, A30).
//
// They drive testdata ps-probe.wasm (sdn-server/internal/wasmrt/testdata), a
// stand-in engine built exactly like the real one. Tests that need the
// patched runtime skip on an unpatched library unless
// SDN_WASM_REQUIRE_PATCHED=1, which the release workflow sets. Long runs
// (30 min soak, 1 h service thread, 10^6 doorbell transitions) take their
// duration from SDN_PS_SOAK and friends; defaults are short.

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
)

var (
	psAOTDir     string
	psAOTDirOnce sync.Once
)

func TestMain(m *testing.M) {
	if child := os.Getenv(childEnv); child != "" {
		os.Exit(runChild(child))
	}
	code := m.Run()
	if psAOTDir != "" {
		os.RemoveAll(psAOTDir)
	}
	os.Exit(code)
}

func envInt(t testing.TB, name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return n
}

var errUnused = errors.New("unused")

func init() { _ = errUnused; _ = fmt.Sprint }
