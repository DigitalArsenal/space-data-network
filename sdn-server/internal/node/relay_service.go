package node

import (
	"context"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/multiformats/go-multiaddr"
)

// OWNER RULE: every public node that is not behind NAT relays, by default.
//
// A network whose relays are only the ones someone remembered to configure
// cannot carry the nodes that most need carrying. Measured: a node behind a
// home router with UPnP became directly reachable in about 40 seconds and found
// 28 peers, while the same build behind a firewall that would not map ports sat
// at 2 peers — the two bootstrap nodes — with ZERO relay reservations after
// seven minutes, because nothing in the fleet offered a reservation to take.
// The nodes that ARE reachable are precisely the ones that can fix that.
//
// Conditional, and bounded. On 2026-08-08 host-01 ran the HOP service
// unconditionally and sat at 98.5% CPU of 2 vCPUs with 780 inbound connections
// from ~700 distinct IPs while its real work starved. Two things keep that from
// recurring: the service only runs while AutoNAT says this node is publicly
// reachable, and it runs under the limits below rather than libp2p's defaults.
//
// The limits are deliberately tighter than relay.DefaultResources(): this is a
// contribution a node makes with its spare capacity, not a service it exists to
// provide. An operator who wants the bigger numbers sets enable_relay: always
// and gets libp2p's own defaults.
func relayResources() relay.Resources {
	res := relay.DefaultResources()
	res.MaxReservations = 32 // default 128
	res.MaxCircuits = 8      // default 16, per peer
	res.MaxReservationsPerIP = 4
	res.MaxReservationsPerASN = 8
	res.ReservationTTL = 30 * time.Minute
	res.Limit = &relay.RelayLimit{
		Duration: 2 * time.Minute,
		Data:     128 * 1024, // 128 KiB strict anonymous cap
	}
	return res
}

// authenticatedRelayResources elevates circuit-relay HOP capacity when an
// authenticated org/home-account relay ACL is enforced, separating anonymous
// strangers from enrolled home/org peers (#3357, T-11).
func authenticatedRelayResources() relay.Resources {
	res := relay.DefaultResources()
	res.MaxReservations = 512
	res.MaxCircuits = 32
	res.MaxReservationsPerIP = 32
	res.MaxReservationsPerASN = 64
	res.ReservationTTL = time.Hour
	res.Limit = &relay.RelayLimit{
		Duration: 15 * time.Minute,
		Data:     16 * 1024 * 1024, // 16 MiB per authenticated relayed session
	}
	return res
}

// RelayQuotaACL separates authenticated home/org account peers from anonymous
// relay callers: authenticated peers may always reserve/connect up to the
// elevated pool, while anonymous peers stay strictly capped to the anonymous
// budget (max 32 reservations, max 4/IP) (#3357).
type RelayQuotaACL struct {
	mu              sync.Mutex
	isAuthenticated func(peer.ID) bool
	maxAnonReserve  int
	maxAnonPerIP    int
	anonReserveByID map[peer.ID]time.Time
	anonReserveByIP map[string]map[peer.ID]time.Time
	ttl             time.Duration
}

// NewRelayQuotaACL constructs a tiered relay ACL.
func NewRelayQuotaACL(isAuthenticated func(peer.ID) bool) *RelayQuotaACL {
	return &RelayQuotaACL{
		isAuthenticated: isAuthenticated,
		maxAnonReserve:  32,
		maxAnonPerIP:    4,
		anonReserveByID: make(map[peer.ID]time.Time),
		anonReserveByIP: make(map[string]map[peer.ID]time.Time),
		ttl:             30 * time.Minute,
	}
}

func (a *RelayQuotaACL) pruneLocked(now time.Time) {
	for pid, exp := range a.anonReserveByID {
		if now.After(exp) {
			delete(a.anonReserveByID, pid)
		}
	}
	for ip, peersMap := range a.anonReserveByIP {
		for pid, exp := range peersMap {
			if now.After(exp) {
				delete(peersMap, pid)
			}
		}
		if len(peersMap) == 0 {
			delete(a.anonReserveByIP, ip)
		}
	}
}

func relayIPFromMultiaddr(addr multiaddr.Multiaddr) string {
	if addr == nil {
		return ""
	}
	if v, err := addr.ValueForProtocol(multiaddr.P_IP4); err == nil {
		return v
	}
	if v, err := addr.ValueForProtocol(multiaddr.P_IP6); err == nil {
		return v
	}
	return ""
}

// AllowReserve implements relay.ACLFilter.
func (a *RelayQuotaACL) AllowReserve(p peer.ID, addr multiaddr.Multiaddr) bool {
	if a == nil {
		return true
	}
	if a.isAuthenticated != nil && a.isAuthenticated(p) {
		return true
	}
	now := time.Now().UTC()
	ip := relayIPFromMultiaddr(addr)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(now)
	if _, already := a.anonReserveByID[p]; already {
		a.anonReserveByID[p] = now.Add(a.ttl)
		return true
	}
	if len(a.anonReserveByID) >= a.maxAnonReserve {
		return false
	}
	if ip != "" {
		if len(a.anonReserveByIP[ip]) >= a.maxAnonPerIP {
			return false
		}
		if a.anonReserveByIP[ip] == nil {
			a.anonReserveByIP[ip] = make(map[peer.ID]time.Time)
		}
		a.anonReserveByIP[ip][p] = now.Add(a.ttl)
	}
	a.anonReserveByID[p] = now.Add(a.ttl)
	return true
}

// AllowConnect implements relay.ACLFilter.
func (a *RelayQuotaACL) AllowConnect(src peer.ID, _ multiaddr.Multiaddr, dest peer.ID) bool {
	if a == nil {
		return true
	}
	if a.isAuthenticated != nil && (a.isAuthenticated(src) || a.isAuthenticated(dest)) {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(time.Now().UTC())
	_, destReserved := a.anonReserveByID[dest]
	return destReserved
}

func (n *Node) relayOptions() []relay.Option {
	acl := NewRelayQuotaACL(n.isAuthenticatedRelayPeer)
	return []relay.Option{
		relay.WithResources(authenticatedRelayResources()),
		relay.WithACL(acl),
	}
}

func (n *Node) isAuthenticatedRelayPeer(id peer.ID) bool {
	if n == nil || id == "" {
		return false
	}
	if n.peerAdmission != nil && n.peerAdmission.IsAuthenticatedPeer(id) {
		return true
	}
	if n.peerRegistry != nil && n.peerRegistry.EffectiveTrustLevel(id) >= 3 { // peers.Trusted
		return true
	}
	return false
}

// runAutoRelayService starts the circuit-relay HOP service while this node is
// publicly reachable and stops it when it is not. It returns when ctx is done.
func (n *Node) runAutoRelayService(ctx context.Context) {
	if n == nil || n.host == nil {
		return
	}

	sub, err := n.host.EventBus().Subscribe(new(event.EvtLocalReachabilityChanged))
	if err != nil {
		log.Warnf("Relay auto-mode unavailable (reachability events): %v; this node will not relay", err)
		return
	}
	defer sub.Close()

	var (
		mu      sync.Mutex
		running *relay.Relay
	)
	stop := func(reason string) {
		mu.Lock()
		defer mu.Unlock()
		if running == nil {
			return
		}
		if closeErr := running.Close(); closeErr != nil {
			log.Warnf("Circuit-relay HOP service did not close cleanly: %v", closeErr)
		}
		running = nil
		log.Infof("Circuit-relay HOP service STOPPED: %s", reason)
	}
	defer stop("node shutting down")

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.Out():
			if !ok {
				return
			}
			changed, isReachability := ev.(event.EvtLocalReachabilityChanged)
			if !isReachability {
				continue
			}
			switch changed.Reachability {
			case network.ReachabilityPublic:
				mu.Lock()
				already := running != nil
				mu.Unlock()
				if already {
					continue
				}
				started, startErr := relay.New(n.host, n.relayOptions()...)
				if startErr != nil {
					log.Warnf("Could not start the circuit-relay HOP service: %v", startErr)
					continue
				}
				mu.Lock()
				running = started
				mu.Unlock()
				res := relayResources()
				log.Infof("Circuit-relay HOP service STARTED: AutoNAT reports this node publicly reachable, so it now "+
					"carries traffic for peers that cannot be dialed (max %d reservations, %d circuits per peer, %s TTL). "+
					"Set network.enable_relay: never to opt out.",
					res.MaxReservations, res.MaxCircuits, res.ReservationTTL)
			case network.ReachabilityPrivate:
				stop("AutoNAT reports this node is behind NAT; a node that cannot be dialed cannot relay")
			default:
				// Unknown: leave whatever state we are in. Flapping the service
				// on every inconclusive probe would be worse than either answer.
			}
		}
	}
}
