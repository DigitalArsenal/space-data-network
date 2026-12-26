package node

import (
	"time"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

const peerEPMRequestCooldown = 5 * time.Minute

type epmExchangeNotifee struct {
	node *Node
}

func (e *epmExchangeNotifee) Listen(network.Network, multiaddr.Multiaddr)      {}
func (e *epmExchangeNotifee) ListenClose(network.Network, multiaddr.Multiaddr) {}
func (e *epmExchangeNotifee) OpenedStream(network.Network, network.Stream)     {}
func (e *epmExchangeNotifee) ClosedStream(network.Network, network.Stream)     {}

// Disconnected taps the node_activity_read activity ring (M2 activity
// capability, caps/nodeactivity.go). e.node.activityRing.Append is
// nil/panic-safe, so this is safe even before/after e.node is fully torn
// down.
func (e *epmExchangeNotifee) Disconnected(_ network.Network, conn network.Conn) {
	if e == nil || e.node == nil || conn == nil {
		return
	}
	e.node.activityRing.Append("peer_disconnected", conn.RemotePeer().String(), "")
}

func (e *epmExchangeNotifee) Connected(_ network.Network, conn network.Conn) {
	if e == nil || e.node == nil || conn == nil {
		return
	}
	// Tap the activity ring (M2 activity capability, caps/nodeactivity.go)
	// before the existing EPM-exchange side effect below.
	e.node.activityRing.Append("peer_connected", conn.RemotePeer().String(), "")
	e.node.requestConnectedPeerEPM(conn.RemotePeer(), "peer-connect")
	// A producer this node follows lanes from is asked for the completions
	// it states for the publications held of them (follow_completion.go).
	e.node.producerConnected(conn.RemotePeer())
}

func (n *Node) requestEPMFromConnectedPeers(source string) {
	if n == nil || n.host == nil {
		return
	}
	for _, conn := range n.host.Network().Conns() {
		if conn == nil {
			continue
		}
		n.requestConnectedPeerEPM(conn.RemotePeer(), source)
	}
}

func (n *Node) requestConnectedPeerEPM(pid peer.ID, source string) {
	if source == "peer-connect" && !n.expectsPeerEPM(pid) {
		return
	}
	if !n.reserveConnectedPeerEPMRequest(pid) {
		return
	}
	go n.requestPeerEPM(pid)
}

// requestPeerEPM asks a peer for its EPM, which is filed with the node's
// records when it proves the peer.
func (n *Node) requestPeerEPM(pid peer.ID) {
	if n == nil || pid == "" || n.epmService == nil || n.host == nil {
		return
	}
	if err := n.epmService.RequestPeerEPM(n.ctx, n.host, pid); err != nil {
		log.Debugf("Failed to fetch EPM for peer %s: %v", pid, err)
		return
	}
	n.publishPeerEPMToBlockstore(pid)
}

// expectsPeerEPM says whether a peer that has just connected is asked for its
// EPM. A peer this node TRUSTS is a publisher whose records it accepts, and its
// signed profile is what names those records in the dashboard — so it is asked
// on every connect whether or not it advertises.
func (n *Node) expectsPeerEPM(pid peer.ID) bool {
	return n.hasSDNAdvertisementPeer(pid) || n.peerRegistry != nil && n.peerRegistry.IsTrusted(pid) || n.speaksEPMExchange(pid)
}

func (n *Node) speaksEPMExchange(pid peer.ID) bool {
	if n.host == nil {
		return false
	}
	known, err := n.host.Peerstore().SupportsProtocols(pid, epm.EPMExchangeProtocolID)
	return err == nil && len(known) > 0
}

// SetPeerEPMUpdatedHook registers a callback triggered whenever a newly
// fetched peer EPM is persisted, so the status broadcaster pushes an updated
// $NST frame immediately instead of waiting for the next tick (#1865).
func (n *Node) SetPeerEPMUpdatedHook(fn func()) {
	if n == nil {
		return
	}
	n.epmExchangeMu.Lock()
	n.peerEPMUpdatedHook = fn
	n.epmExchangeMu.Unlock()
}

func (n *Node) notifyPeerEPMUpdated() {
	if n == nil {
		return
	}
	n.epmExchangeMu.Lock()
	fn := n.peerEPMUpdatedHook
	n.epmExchangeMu.Unlock()
	if fn != nil {
		fn()
	}
}

// followPeerEPMs lists a peer in the directory and tells the status hook when
// an EPM of it is filed, however it came.
func (n *Node) followPeerEPMs() {
	n.epmService.SetOnPeerEPMStored(func(pid peer.ID, record []byte) {
		if n.directorySvc != nil && len(record) > 0 {
			if info, err := discoveredNodeEPMJSON(record, pid); err == nil {
				cid, _ := epm.ComputeEPMCID(record)
				_ = n.directorySvc.UpsertNodeEPMJSON(info, cid, "epm-exchange")
			}
		}
		n.notifyPeerEPMUpdated()
	})
}

// startIdentifyEPMSubscriber starts the on-identify EPM exchange listener
// inside Node.Start() before bootstrap dials and inbound connections complete,
// so no peer discovered at startup misses its EPM download (#1865).
func (n *Node) startIdentifyEPMSubscriber() {
	if n == nil || n.host == nil || n.ctx == nil {
		return
	}
	sub, err := n.host.EventBus().Subscribe(new(event.EvtPeerIdentificationCompleted))
	if err != nil {
		log.Warnf("epm-exchange: identify-event subscription failed: %v", err)
		return
	}
	go func() {
		defer sub.Close()
		for {
			select {
			case <-n.ctx.Done():
				return
			case raw, ok := <-sub.Out():
				if !ok {
					return
				}
				evt, ok := raw.(event.EvtPeerIdentificationCompleted)
				if !ok || evt.Peer == "" || evt.Peer == n.host.ID() {
					continue
				}
				pid := evt.Peer
				if !n.speaksEPMExchange(pid) {
					continue
				}
				n.requestConnectedPeerEPM(pid, "peer-identify")
			}
		}
	}()
}

func (n *Node) reserveConnectedPeerEPMRequest(pid peer.ID) bool {
	if n == nil || pid == "" || n.host == nil || n.ctx == nil {
		return false
	}
	if pid == n.host.ID() {
		return false
	}
	select {
	case <-n.ctx.Done():
		return false
	default:
	}

	now := time.Now().UTC()
	n.epmExchangeMu.Lock()
	defer n.epmExchangeMu.Unlock()

	if n.epmExchangeLastRequest == nil {
		n.epmExchangeLastRequest = make(map[peer.ID]time.Time)
	}
	if last, ok := n.epmExchangeLastRequest[pid]; ok && now.Sub(last) < peerEPMRequestCooldown {
		return false
	}
	if len(n.epmExchangeLastRequest) >= 4096 {
		for id, last := range n.epmExchangeLastRequest {
			if now.Sub(last) >= peerEPMRequestCooldown {
				delete(n.epmExchangeLastRequest, id)
			}
		}
		if len(n.epmExchangeLastRequest) >= 4096 {
			log.Debugf("epm-connect: request for %s refused: discovery cooldown capacity", pid)
			return false
		}
	}
	n.epmExchangeLastRequest[pid] = now
	return true
}
