package node

import (
	"fmt"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
)

// persistFlowServiceConfig writes an updated generic flow-service config map
// back into the node's in-memory Flows.Services entry and, when the node was
// loaded from a config file, persists the YAML config atomically.
func (n *Node) persistFlowServiceConfig(moduleID string, cfg map[string]interface{}) error {
	if n == nil || n.config == nil {
		return nil
	}
	n.flowConfigMu.Lock()
	defer n.flowConfigMu.Unlock()

	var flowRef string
	if n.plugins != nil {
		if sf, ok := n.plugins.Get(moduleID).(*flowrt.ServiceFlow); ok && sf != nil {
			flowRef = strings.TrimSpace(sf.FlowRef())
		}
	}

	matched := -1
	for i := range n.config.Flows.Services {
		svcRef := strings.TrimSpace(n.config.Flows.Services[i].Flow)
		if svcRef == "" {
			continue
		}
		if (flowRef != "" && svcRef == flowRef) || svcRef == moduleID {
			matched = i
			break
		}
	}
	if matched >= 0 {
		copied := make(map[string]interface{}, len(cfg))
		for k, v := range cfg {
			copied[k] = v
		}
		n.config.Flows.Services[matched].Config = copied
	}

	path := strings.TrimSpace(n.config.SourcePath)
	if path == "" {
		return nil
	}
	if err := config.Save(path, n.config); err != nil {
		return fmt.Errorf("save node config %s: %w", path, err)
	}
	return nil
}
