package node

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
)

func newTestIdentityBundleNode(t *testing.T) *Node {
	t.Helper()

	hw := newTestHDWalletModule(t)
	basePath := t.TempDir()
	t.Setenv("SDN_KEY_PASSWORD", "test-password")

	return &Node{
		ctx: context.Background(),
		config: &config.Config{
			Storage: config.StorageConfig{
				Path: filepath.Join(basePath, "data"),
			},
		},
		hdwallet: hw,
	}
}

func newTestHDWalletModule(t *testing.T) *wasm.HDWalletModule {
	t.Helper()

	wasmPath := mustFindHDWalletWasmPath(t)
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("read hd wallet wasm %s: %v", wasmPath, err)
	}

	hw, err := wasm.NewHDWalletModuleFromBytes(context.Background(), wasmBytes)
	if err != nil {
		t.Fatalf("NewHDWalletModuleFromBytes: %v", err)
	}

	entropy := make([]byte, 64)
	if _, err := rand.Read(entropy); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := hw.InjectEntropy(context.Background(), entropy); err != nil {
		t.Fatalf("InjectEntropy: %v", err)
	}
	return hw
}

func mustFindHDWalletWasmPath(t *testing.T) string {
	t.Helper()

	candidates := []string{
		os.Getenv("HD_WALLET_WASM_PATH"),
		"sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
		"../../sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
		"../../../sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm",
		"../../hd-wallet-wasm/build-wasi/wasm/hd-wallet-wasi.wasm",
		"../../../hd-wallet-wasm/build-wasi/wasm/hd-wallet-wasi.wasm",
		"../../../../hd-wallet-wasm/build-wasi/wasm/hd-wallet-wasi.wasm",
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	t.Skip("pure HD wallet WASI artifact not available in this checkout")
	return ""
}
