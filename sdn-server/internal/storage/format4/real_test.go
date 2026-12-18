package format4_test

// The lifecycle on the REAL engine: the embedded release, or
// SDN_P4_WASM (a build of the engine's task branch) during development. They
// need the patched runtime (the release's static WasmEdge; CI's substrate
// lane) and skip without an engine or on an upstream library, unless
// SDN_WASM_REQUIRE_PATCHED=1.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/internal/cidv1"
	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

var (
	realAOTOnce sync.Once
	realAOTDir  string
)

// realWasm is the engine under test, or a skip.
func realWasm(t testing.TB) []byte {
	t.Helper()
	if !flatsqlrt.NativeHostIOSupported() {
		t.Skip("the C host I/O module is not available on this platform")
	}
	if rep := wasmrt.SubstrateStatus(); !rep.Patched() {
		if os.Getenv("SDN_WASM_REQUIRE_PATCHED") == "1" {
			t.Fatalf("runtime is not patched: %+v", rep)
		}
		t.Skipf("linked libwasmedge lacks the SDN runtime patches (%+v)", rep)
	}
	if p := os.Getenv("SDN_P4_WASM"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if len(flatsqlrt.P4ThreadsWasm()) == 0 {
		t.Skip("no format-4 engine: none is embedded yet and SDN_P4_WASM is unset")
	}
	return flatsqlrt.P4ThreadsWasm()
}

// putIn is a PUT record of plain at source time ts.
func putIn(plain []byte, ts int64) format4.In {
	return format4.In{CID: cidv1.Of(plain), Plain: plain, TS: ts}
}

// realAOT is a per-user AOT cache: the key is the artifact's sha256 and the
// runtime tag, so a stale entry never loads and a warm run skips the compile.
func realAOT(t testing.TB) string {
	realAOTOnce.Do(func() {
		base, err := os.UserCacheDir()
		if err != nil {
			base = os.TempDir()
		}
		realAOTDir = filepath.Join(base, "sdn-format4-test-aot")
	})
	return realAOTDir
}

func openReal(t testing.TB, root string, mode format4.CreateMode, floor uint64, onFail func(error)) *format4.Engine {
	t.Helper()
	wasm := realWasm(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	e, err := format4.Open(ctx, format4.Options{DataRoot: root, Create: mode, GseqFloor: floor, Cores: 4, Wasm: wasm,
		AOTCacheDir: realAOT(t), CompileOnMiss: true, OnFailure: onFail})
	if err != nil {
		t.Fatalf("Open(%s, mode %d): %v", root, mode, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = e.Close(ctx)
	})
	return e
}
