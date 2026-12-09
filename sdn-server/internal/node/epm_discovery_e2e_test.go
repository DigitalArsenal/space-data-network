package node

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/identify"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/status"
	"github.com/spacedatanetwork/sdn-server/internal/status/nst"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
)

func testE2EDerivedIdentity(t *testing.T, seed byte) *wasm.DerivedIdentity {
	t.Helper()
	idPriv, _, err := crypto.GenerateSecp256k1Key(bytes.NewReader(bytes.Repeat([]byte{seed}, 64)))
	if err != nil {
		t.Fatalf("GenerateSecp256k1Key: %v", err)
	}
	sigPriv, sigPub, err := crypto.GenerateEd25519Key(bytes.NewReader(bytes.Repeat([]byte{seed + 1}, 64)))
	if err != nil {
		t.Fatalf("GenerateEd25519Key: %v", err)
	}
	grantPriv, grantPub, err := crypto.GenerateEd25519Key(bytes.NewReader(bytes.Repeat([]byte{seed + 2}, 64)))
	if err != nil {
		t.Fatalf("GenerateEd25519Key grant: %v", err)
	}
	pid, err := peer.IDFromPublicKey(idPriv.GetPublic())
	if err != nil {
		t.Fatalf("IDFromPublicKey: %v", err)
	}
	return &wasm.DerivedIdentity{
		IdentityPrivKey:     idPriv,
		IdentityPubKey:      idPriv.GetPublic(),
		SigningPrivKey:      sigPriv,
		SigningPubKey:       sigPub,
		EncryptionKey:       bytes.Repeat([]byte{seed + 3}, 32),
		EncryptionPub:       bytes.Repeat([]byte{seed + 4}, 32),
		GrantSigningPrivKey: grantPriv,
		GrantSigningPubKey:  grantPub,
		PeerID:              pid,
	}
}

// One E2E for #1865: real libp2p peer discovery immediately downloads a peer's
// signed $EPM on EvtPeerIdentificationCompleted, populates TrustedPeer.Name /
// Organization and $NST DN / ORGANIZATION, notifies the status hook, and
// projects publicly observed non-browser-dialable SDN peers in PeerDirectory
// while continuing to exclude private-loopback-only peers.
func TestPeerDiscoveryEagerEPMAndPeerDirectoryE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	newHost := func(extraAddr string, priv crypto.PrivKey) host.Host {
		opts := []libp2p.Option{
			libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
			libp2p.UserAgent("spacedatanetwork/1.2.10-e2e"),
			libp2p.DisableRelay(),
		}
		if priv != nil {
			opts = append(opts, libp2p.Identity(priv))
		}
		if extraAddr != "" {
			opts = append(opts, libp2p.AddrsFactory(func(addrs []ma.Multiaddr) []ma.Multiaddr {
				return append(addrs, ma.StringCast(extraAddr))
			}))
		}
		h, err := libp2p.New(opts...)
		if err != nil {
			t.Fatalf("libp2p.New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}

	localIdent := testE2EDerivedIdentity(t, 0x11)
	remoteIdent := testE2EDerivedIdentity(t, 0x21)

	localHost := newHost("", localIdent.IdentityPrivKey)
	remoteHost := newHost("/ip4/40.160.35.18/tcp/42454/ws", remoteIdent.IdentityPrivKey)
	privateOnlyHost := newHost("", nil)
	readerHost := newHost("", nil)

	// Set up remoteHost with a real signed EPM carrying DN + LegalName.
	remoteDir := t.TempDir()
	remoteReg := peers.NewRegistry(false, nil)
	remoteEPM := epm.NewService(remoteIdent, remoteReg, remoteHost.ID(), "", remoteDir)
	if err := remoteEPM.Init(); err != nil {
		t.Fatalf("remote EPM Init: %v", err)
	}
	if err := remoteEPM.UpdateProfile(&epm.Profile{
		DN:        "tokyo-edge-01",
		LegalName: "Space Data Network",
	}); err != nil {
		t.Fatalf("remote UpdateProfile: %v", err)
	}
	remoteEPM.RegisterProtocol(remoteHost)

	// Set up local node with eager identify EPM subscriber + PeerDirectory.
	localDir := t.TempDir()
	localReg := peers.NewRegistry(false, nil)
	localEPM := epm.NewService(localIdent, localReg, localHost.ID(), "", localDir)
	if err := localEPM.Init(); err != nil {
		t.Fatalf("local EPM Init: %v", err)
	}
	localEPM.RegisterProtocol(localHost)

	n := &Node{
		ctx:                    ctx,
		host:                   localHost,
		peerRegistry:           localReg,
		epmService:             localEPM,
		epmExchangeLastRequest: make(map[peer.ID]time.Time),
	}
	notified := make(chan struct{}, 4)
	n.SetPeerEPMUpdatedHook(func() {
		select {
		case notified <- struct{}{}:
		default:
		}
	})
	epm.RegisterPeerDirectory(localHost, localReg).SetAdvertisementSource(
		n.SDNAdvertisementFlagsByPeer,
		n.SDNAdvertisementAddrsByPeer,
	)
	n.startIdentifyEPMSubscriber()

	// Connect untrusted remoteHost + privateOnlyHost + readerHost over loopback.
	for _, other := range []host.Host{remoteHost, privateOnlyHost, readerHost} {
		if err := localHost.Connect(ctx, peer.AddrInfo{ID: other.ID(), Addrs: other.Network().ListenAddresses()}); err != nil {
			t.Fatalf("connect %s: %v", other.ID().ShortString(), err)
		}
		conn := localHost.Network().ConnsToPeer(other.ID())[0]
		select {
		case <-localHost.(interface{ IDService() identify.IDService }).IDService().IdentifyWait(conn):
		case <-ctx.Done():
			t.Fatalf("identify wait timed out: %v", ctx.Err())
		}
	}

	// 1. Eager EPM download fires on peer discovery without manual trigger or 2-minute pump.
	select {
	case <-notified:
	case <-time.After(10 * time.Second):
		t.Fatal("expected peerEPMUpdatedHook to fire immediately after peer identification")
	}

	tp, err := localReg.GetPeer(remoteHost.ID())
	if err != nil || tp == nil || len(tp.EPMData) == 0 {
		t.Fatalf("expected remote EPM cached in registry, got err=%v tp=%+v", err, tp)
	}
	if tp.Name != "tokyo-edge-01" || tp.Organization != "Space Data Network" {
		t.Fatalf("expected TrustedPeer Name/Organization populated from EPM, got Name=%q Org=%q", tp.Name, tp.Organization)
	}

	// 2. $NST status frame carries real DN & ORGANIZATION (never blank/Node-xx).
	snap := epm.BuildGraphSnapshot(localHost, localReg)
	observed := epm.BuildObservedSDNPeers(snap, localReg.ListPeers(), nil, nil)
	frame := status.BuildNodeStatusSet(status.Input{
		Snapshot:   snap,
		Observed:   observed,
		SelfPeerID: localHost.ID().String(),
	})
	set := nst.GetSizePrefixedRootAsNodeStatusSet(frame, 0)
	foundRemoteInNST := false
	var row nst.NodeStatus
	for i := 0; i < set.NodesLength(); i++ {
		if set.Nodes(&row, i) && string(row.PEER_ID()) == remoteHost.ID().String() {
			foundRemoteInNST = true
			if string(row.DN()) != "tokyo-edge-01" || string(row.ORGANIZATION()) != "Space Data Network" {
				t.Fatalf("$NST row missing EPM name/org: DN=%q ORG=%q", string(row.DN()), string(row.ORGANIZATION()))
			}
		}
	}
	if !foundRemoteInNST {
		t.Fatal("remote peer missing from $NST status set")
	}

	// 3. PeerDirectory reports publicly-addressed non-browser-dialable remoteHost
	//    with its PROFILE_CID and zero leaked private addrs, while excluding privateOnlyHost.
	stream, err := readerHost.NewStream(ctx, localHost.ID(), epm.PeerDirectoryProtocolID)
	if err != nil {
		t.Fatalf("open peer-directory stream: %v", err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
	if err := syncwire.Request(stream, syncwire.QRPFields{Limit: 128}); err != nil {
		t.Fatalf("directory request: %v", err)
	}
	resp, err := syncwire.ReadFrame(stream, 1<<20)
	if err != nil {
		t.Fatalf("directory read: %v", err)
	}
	page, err := syncwire.ParseQRP(resp)
	if err != nil {
		t.Fatalf("ParseQRP: %v", err)
	}
	cols, rows := syncwire.Rows(page)
	foundRemoteDir := false
	for _, r := range rows {
		pid := r[cols["PEER_ID"]].Text
		if pid == privateOnlyHost.ID().String() {
			t.Fatal("private-loopback-only peer must stay excluded from PeerDirectory")
		}
		if pid == remoteHost.ID().String() {
			foundRemoteDir = true
			if r[cols["PROFILE_CID"]].Text == "" {
				t.Fatal("remote peer in PeerDirectory missing PROFILE_CID")
			}
			if r[cols["MULTIADDR_0"]].Text != "" {
				t.Fatalf("non-browser addr leaked into MULTIADDR_0: %q", r[cols["MULTIADDR_0"]].Text)
			}
		}
	}
	if !foundRemoteDir {
		t.Fatal("publicly observed non-browser-dialable SDN peer missing from PeerDirectory")
	}
}
