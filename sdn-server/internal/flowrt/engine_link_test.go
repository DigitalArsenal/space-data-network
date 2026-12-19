package flowrt

// Loop C.7 direct-linkage host tests: shim identity, linked-artifact
// detection, and the poison-recovery contract (poison the store engine →
// the mount recovers by recovering the engine and re-instantiating its
// linked flow instances against the replacement).

import (
	_ "embed"
	"os"

	"github.com/spacedatanetwork/sdn-server/internal/modulert"
)

// readFlowArtifactForTest reads the bundle's portable wasm (publication
// trailer stripped, like LoadMountedFlow does).
func readFlowArtifactForTest(dist string) ([]byte, error) {
	wasmPath, _, err := resolveFlowArtifact(dist, nil)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, err
	}
	return modulert.StripPublicationTrailer(b), nil
}
