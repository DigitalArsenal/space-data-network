package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/addressbook"
	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/node"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/trust"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
	"github.com/spacedatanetwork/sdn-server/plugins"
)

// registerNodeFirstReadLanes mounts every baseline node-first frame lane.
// Trust edges and claims live here rather than behind the optional rules
// engine, so a node without that service still has the complete dashboard API.
func registerNodeFirstReadLanes(mux *http.ServeMux, n *node.Node, requireAuth bool, resolveAuth func() *auth.Handler) *api.TrustHandler {
	nodes := api.NewNodesHandler(api.NodesHandlerOptions{
		SelfPeerID: n.PeerID().String(),
		Self:       n.EPMService(),
		Profiles: func() []api.NodeProfile {
			return heldNodeProfiles(n)
		},
		Open: func(record []byte) []byte {
			if n.Store() == nil || !epm.IsSealedEPM(record) {
				return nil
			}
			open, err := n.Store().OpenRecord("EPM.fbs", record)
			if err != nil {
				log.Warnf("Open an EPM encrypted for this node: %v", err)
				return nil
			}
			return open
		},
	})
	nodes.RegisterRoutes(mux, func(inner http.HandlerFunc) http.HandlerFunc {
		return gateNodeEPMWrite(inner, requireAuth, resolveAuth)
	})

	modules := api.NewModulesHandler(func() plugins.RuntimeSnapshot {
		snapshot := plugins.RuntimeSnapshot{
			GeneratedAt: time.Now().UTC().Format(time.RFC3339),
			Modules:     []plugins.RuntimeModuleEntry{},
		}
		if manager := n.PluginManager(); manager != nil {
			snapshot = manager.RuntimeSnapshot()
		}
		mergeModuleRuntimeCatalog(&snapshot, n.PluginRegistry())
		snapshot.Count = len(snapshot.Modules)
		return snapshot
	})
	mux.Handle(api.ModulesPath, modules)

	selfPeerID := n.PeerID().String()
	graph := trust.NewGraph()
	var edgeStore *trust.Store
	if flat := n.Store(); flat != nil {
		var err error
		edgeStore, err = trust.NewStoreWithFlatSQL(flat)
		if err != nil {
			log.Warnf("Trust edge store unavailable: %v", err)
		} else if heldGraph, loadErr := edgeStore.LoadVerifiedGraph(func(rec trust.EdgeRecord) bool {
			if rec.ProviderPeerID == "" || rec.ProviderPeerID != rec.Truster || len(rec.ProviderSignature) == 0 {
				return false
			}
			payload, err := trust.EdgeSigningPayload(rec)
			if err != nil {
				return false
			}
			if trusterID, err := peer.Decode(rec.Truster); err == nil {
				if pub, pkErr := trusterID.ExtractPublicKey(); pkErr == nil && pub != nil {
					if ok, vErr := pub.Verify(payload, rec.ProviderSignature); vErr == nil && ok {
						return true
					}
				}
			}
			if profile := heldNodeEPM(n, rec.ProviderPeerID); len(profile) > 0 {
				if epm.VerifyEPMSignature(profile) == nil && epm.VerifyDetachedSignature(profile, payload, rec.ProviderSignature) == nil {
					return true
				}
			}
			return false
		}); loadErr != nil {
			log.Warnf("Stored trust graph unavailable: %v", loadErr)
		} else {
			graph = heldGraph
		}
	}
	service := trust.NewService(graph, nil)
	service.TrackEvaluator(selfPeerID)
	signingKey, signingErr := storefrontSigningKeyFromRaw(n.SigningKey())
	if signingErr != nil {
		log.Warnf("Node-first trust and claim signing unavailable: %v", signingErr)
	}
	protect := nodeFirstOperatorProtect(requireAuth, resolveAuth)
	trustHandler := api.NewTrustHandler(service)
	trustHandler.Store = edgeStore
	trustHandler.ResolveEPM = func(peerID string) []byte { return heldNodeEPM(n, peerID) }
	trustHandler.SelfPeerID = selfPeerID
	trustHandler.SigningKey = signingKey
	trustHandler.PeerRegistry = n.PeerRegistry()
	trustHandler.Protect = protect

	claims := api.NewClaimsHandler(api.ClaimsHandlerOptions{
		SelfPeerID: selfPeerID,
		SigningKey: signingKey,
		Store:      api.NewFlatSQLClaimFrameStore(n.Store()),
		ResolveEPM: func(claimant string) []byte { return heldNodeEPM(n, claimant) },
		Trusted: func(claimant string) bool {
			if trustHandler.Engine != nil {
				status, ok := trustHandler.Service.Status(selfPeerID, claimant)
				return ok && status.Trusted
			}
			return peerRegistryTrusts(n.PeerRegistry(), claimant)
		},
		Protect: protect,
	})
	registerNodeFirstTrustAndClaimLanes(mux, trustHandler, claims)
	return trustHandler
}

func registerNodeFirstTrustAndClaimLanes(mux *http.ServeMux, trustHandler *api.TrustHandler, claims *api.ClaimsHandler) {
	trustHandler.RegisterEdgeRoutes(mux)
	claims.RegisterRoutes(mux)
}

func nodeFirstOperatorProtect(requireAuth bool, resolveAuth func() *auth.Handler) func(http.HandlerFunc) http.HandlerFunc {
	return func(inner http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if requireAuth {
				var handler *auth.Handler
				if resolveAuth != nil {
					handler = resolveAuth()
				}
				if handler == nil {
					http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
					return
				}
				if !handler.RequireTrust(w, r, peers.Admin) {
					return
				}
			}
			inner(w, r)
		}
	}
}

func peerRegistryTrusts(registry api.TrustPeerRegistry, peerID string) bool {
	if registry == nil {
		return false
	}
	id, err := peer.Decode(strings.TrimSpace(peerID))
	return err == nil && registry.IsTrusted(id)
}

// heldProfileFrames is every held node profile as its size-prefixed frame.
func heldProfileFrames(n *node.Node) [][]byte {
	var out [][]byte
	for _, profile := range heldNodeProfiles(n) {
		out = append(out, profile.Frame)
	}
	return out
}

// contactCardReader reads contact cards the way the address book does and
// takes only a signed profile that verifies and names its peer (owner
// 2026-10-07: contacts are nodes and accounts). A card names its identity by
// keys or by the link to its record, not a peer ID (owner law 2026-08-04), so
// a card whose profile this node neither holds nor finds is refused rather
// than guessed at.
func contactCardReader(n *node.Node) peers.CardReader {
	held := func() [][]byte { return heldProfileFrames(n) }
	fetch := linkedProfile(n)
	return func(card, qr string) (peers.ContactCard, error) {
		text, _, refusal := addressbook.CardText(card, qr)
		if text == "" {
			return peers.ContactCard{}, errors.New(refusal)
		}
		if profile, _, _ := addressbook.CardProfile(text, held, fetch, ""); profile != nil && epm.VerifyEPMSignature(profile) == nil {
			if named, err := epm.PeerIDFromEPM(profile); err == nil {
				if id, err := peer.Decode(named); err == nil {
					// A QR code's card only links the keys; the contact
					// keeps the record's full card.
					if full, err := vcard.EPMToVCard(profile); err == nil && len(vcard.SignKeyFromVCard(text)) == 0 {
						text = full
					}
					return peers.ContactCard{ID: id, VCard: text, Profile: profile}, nil
				}
			}
			return peers.ContactCard{}, errors.New("That card is a person's, not a node's. Add it to the address book.")
		}
		if vcard.RecordCIDFromVCard(text) != "" {
			return peers.ContactCard{}, errors.New("That card's signed profile was not found on the network.")
		}
		if len(vcard.SignKeyFromVCard(text)) > 0 {
			return peers.ContactCard{}, errors.New("This node does not hold that card's signed profile yet.")
		}
		return peers.ContactCard{}, errors.New("That card names no node or account.")
	}
}

// linkedProfile gets the record a scanned card links from the network. The
// card readers check that it is the record linked and that it is signed.
func linkedProfile(n *node.Node) func(cid string) []byte {
	return func(cid string) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		record, err := n.FetchEPM(ctx, cid)
		if err != nil {
			log.Debugf("The profile %s a card links was not found: %v", cid, err)
			return nil
		}
		return record
	}
}

// heldNodeProfiles joins the EPM records of the peers in the registry with the
// directory's copies. The record wins when both sources know the same peer.
func heldNodeProfiles(n *node.Node) []api.NodeProfile {
	if n == nil {
		return nil
	}
	byPeer := make(map[string][]byte)
	if registry := n.PeerRegistry(); registry != nil {
		for _, known := range registry.ListPeers() {
			if known == nil {
				continue
			}
			if record := registry.EPM(known.ID); len(record) > 0 {
				byPeer[known.ID.String()] = record
			}
		}
	}
	if directoryService := n.DirectoryService(); directoryService != nil {
		if profiles, err := directoryService.HeldNodeProfiles(); err == nil {
			for _, profile := range profiles {
				peerID := strings.TrimSpace(profile.PeerID)
				if peerID == "" || len(profile.EPMBytes) == 0 {
					continue
				}
				if _, exists := byPeer[peerID]; !exists {
					byPeer[peerID] = append([]byte(nil), profile.EPMBytes...)
				}
			}
		}
	}
	out := make([]api.NodeProfile, 0, len(byPeer))
	for peerID, frame := range byPeer {
		out = append(out, api.NodeProfile{PeerID: peerID, Frame: frame})
	}
	return out
}

// verifiedHeldEPM is a held profile that passes the node lane's bar: its own
// signature verifies and it names this peer. A node's contact card and code
// come from it when the node is not in the trusted registry (owner
// 2026-10-07: every node's Identity page shows its contact code).
func verifiedHeldEPM(n *node.Node, peerID string) (frame []byte) {
	defer func() {
		if recover() != nil {
			frame = nil
		}
	}()
	frame = heldNodeEPM(n, peerID)
	if len(frame) == 0 || epm.VerifyEPMSignature(frame) != nil {
		return nil
	}
	if advertised, err := epm.PeerIDFromEPM(frame); err != nil || strings.TrimSpace(advertised) != strings.TrimSpace(peerID) {
		return nil
	}
	return frame
}

// heldNodeEPM resolves one profile with the same precedence as the node lane.
func heldNodeEPM(n *node.Node, peerID string) []byte {
	peerID = strings.TrimSpace(peerID)
	if n == nil || peerID == "" {
		return nil
	}
	if peerID == n.PeerID().String() {
		if service := n.EPMService(); service != nil {
			return service.GetNodeEPM()
		}
		return nil
	}
	for _, profile := range heldNodeProfiles(n) {
		if profile.PeerID == peerID {
			return append([]byte(nil), profile.Frame...)
		}
	}
	return nil
}
