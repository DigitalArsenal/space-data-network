// Package retrieverroster names the sources one module runs inside the
// single node. Each instance is a separate module runtime id, with its own
// pull schedule and its own publications, over the node's store.
package retrieverroster

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// instancePattern matches a fleet source id. The runtime id is
// "<module id>@<instance>", so an instance cannot contain '@'.
var instancePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// Roster is retriever-roster.json.
type Roster struct {
	Module       string   `json:"module"`
	PullInterval string   `json:"pull_interval"`
	Instances    []string `json:"instances"`
}

// Load reads the roster from SDN_RETRIEVER_ROSTER or from
// <directory of storagePath>/retriever-roster.json. A missing file is empty.
func Load(storagePath string) (Roster, error) {
	path := strings.TrimSpace(os.Getenv("SDN_RETRIEVER_ROSTER"))
	if path == "" && strings.TrimSpace(storagePath) != "" {
		path = filepath.Join(filepath.Dir(storagePath), "retriever-roster.json")
	}
	if path == "" {
		return Roster{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Roster{}, nil
		}
		return Roster{}, fmt.Errorf("read retriever roster: %w", err)
	}
	var roster Roster
	if err := json.Unmarshal(data, &roster); err != nil {
		return Roster{}, fmt.Errorf("decode retriever roster: %w", err)
	}
	roster.Module = strings.TrimSpace(roster.Module)
	roster.PullInterval = strings.TrimSpace(roster.PullInterval)
	if roster.Module == "" && len(roster.Instances) > 0 {
		return Roster{}, errors.New("retriever roster instances require a module id")
	}
	seen := make(map[string]struct{}, len(roster.Instances))
	clean := make([]string, 0, len(roster.Instances))
	for _, instance := range roster.Instances {
		instance = strings.TrimSpace(instance)
		if !instancePattern.MatchString(instance) {
			return Roster{}, fmt.Errorf("retriever instance %q is not a source id", instance)
		}
		if _, ok := seen[instance]; ok {
			return Roster{}, fmt.Errorf("retriever instance %q is repeated", instance)
		}
		seen[instance] = struct{}{}
		clean = append(clean, instance)
	}
	roster.Instances = clean
	return roster, nil
}

// RuntimeIDs are the plugin-manager ids for one catalog module. No instances
// means the module's own id, which is how catalog modules already load.
func RuntimeIDs(moduleID string, instances []string) []string {
	moduleID = strings.TrimSpace(moduleID)
	if moduleID == "" {
		return nil
	}
	if len(instances) == 0 {
		return []string{moduleID}
	}
	ids := make([]string, 0, len(instances))
	for _, instance := range instances {
		instance = strings.TrimSpace(instance)
		if instance == "" {
			ids = append(ids, moduleID)
			continue
		}
		ids = append(ids, moduleID+"@"+instance)
	}
	return ids
}
