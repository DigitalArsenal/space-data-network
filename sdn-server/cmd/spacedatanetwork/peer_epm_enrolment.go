package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

// loadEnrolledPeerEPMs files operator-managed signed EPM records (*.epm) from
// dir with the node's records, so an enrolled fleet peer's full crypto
// identity is held from provisioning — even while the peer is offline (owner
// directive 2026-07-31: "on instantiation, once the keys are generated, you
// have all the info you need to get this").
//
// Every file must be a signed EPM that proves the peer it names; anything else
// is skipped loudly. Returns how many records were loaded.
func loadEnrolledPeerEPMs(dir string, service *epm.Service) int {
	dir = strings.TrimSpace(dir)
	if dir == "" || service == nil {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Warnf("peer-epm-enrollment: cannot read %s: %v", dir, err)
		return 0
	}
	loaded := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".epm") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		record, err := os.ReadFile(path)
		if err != nil {
			log.Warnf("peer-epm-enrollment: read %s: %v", path, err)
			continue
		}
		if err := service.EnrolPeerEPM(record); err != nil {
			log.Warnf("peer-epm-enrollment: %s skipped: %v", path, err)
			continue
		}
		loaded++
		log.Infof("peer-epm-enrollment: loaded %s (%d bytes)", entry.Name(), len(record))
	}
	return loaded
}
