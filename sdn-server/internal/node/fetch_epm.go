package node

import (
	"context"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

// maxEPMSources is how many connected nodes are asked for one record.
const maxEPMSources = 32

// FetchEPM gets a signed record by its address: from this node, or else from
// the nodes it is connected to. Bitswap asks no node it is merely connected to
// (follow.go peerProducer), so they are peered for the length of the fetch.
func (n *Node) FetchEPM(ctx context.Context, cid string) ([]byte, error) {
	asked := 0
	for _, pid := range n.host.Network().Peers() {
		if asked < maxEPMSources && n.speaksEPMExchange(pid) {
			asked++
			defer n.follows.peerForFetch(pid)()
		}
	}
	return FetchBlock(ctx, n.config.Admin.IPFSAPIURL, cid, epm.MaxEPMSize)
}
