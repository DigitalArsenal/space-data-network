package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"path/filepath"
	"testing"
	"time"

	bitswapclient "github.com/ipfs/boxo/bitswap/client"
	"github.com/ipfs/boxo/bitswap/network/bsnet"
	"github.com/ipfs/boxo/blockstore"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dsSync "github.com/ipfs/go-datastore/sync"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	coreprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	libp2pwebrtc "github.com/libp2p/go-libp2p/p2p/transport/webrtc"
	"github.com/libp2p/go-libp2p/p2p/transport/websocket"
	webtransport "github.com/libp2p/go-libp2p/p2p/transport/webtransport"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/kubo"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
)

func generateLoopbackWildcardTLS(t *testing.T, domain string) (serverTLS *tls.Config, clientTLS *tls.Config) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-autotls-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "*." + domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"*." + domain, "peer." + domain},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}

	leafCert := tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{leafCert},
		},
		&tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    pool,
		}
}

func reserveLoopbackTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback tcp port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func findAddrMatching(addrs []ma.Multiaddr, pred func(ma.Multiaddr) bool) ma.Multiaddr {
	for _, a := range addrs {
		if pred(a) {
			return a
		}
	}
	return nil
}

// TestBrowserPeerConnMgrProtectionE2E proves end-to-end against a real
// in-process Kubo node with HostTransportOptions (shared TCP + AutoTLS-shape
// /tls/sni/.../ws + plain /ws + /webtransport) and a tight BasicConnMgr
// (lowWater=4, highWater=6, gracePeriod=100ms, BrowserProtectCap=2) that:
//
//  1. Inbound browser-transport peers (/tls/ws, /ws, /webtransport) are
//     protected up to BrowserProtectCap and tagged +100, while plain TCP peers
//     on the shared TCP/TLS-WS port are never protected or tagged.
//  2. Under a flood of TCP peers exceeding highWater, TrimOpenConns trims TCP
//     peers down while browser peers survive without disconnect and complete
//     both a follow-up stream echo and a real Bitswap block fetch.
//  3. A multi-connection browser peer (two tabs sharing one PeerID) stays
//     protected when one connection closes and is cleanly unprotected when its
//     last browser connection closes (zero protection leak), automatically
//     promoting a waiting over-cap browser peer into the freed protection slot.
//  4. Outbound dials from the node to a remote /ws listener are not treated as
//     inbound browser peers.
func TestBrowserPeerConnMgrProtectionE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	const (
		autoTLSDomain = "autotls.test"
		echoProto     = coreprotocol.ID("/test/browser-survive-echo/1.0.0")
	)

	serverTLS, clientTLS := generateLoopbackWildcardTLS(t, autoTLSDomain)
	sharedPort := reserveLoopbackTCPPort(t)
	plainTCPListen := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", sharedPort)
	listenStrings := append(
		withAutoTLSListenAddrs([]string{plainTCPListen}, autoTLSDomain),
		"/ip4/127.0.0.1/tcp/0/ws",
		"/ip4/127.0.0.1/udp/0/quic-v1/webtransport",
		"/ip4/127.0.0.1/udp/0/webrtc-direct",
	)
	listenAddrs := make([]ma.Multiaddr, 0, len(listenStrings))
	for _, raw := range listenStrings {
		a, err := ma.NewMultiaddr(raw)
		if err != nil {
			t.Fatalf("parse listen multiaddr %q: %v", raw, err)
		}
		listenAddrs = append(listenAddrs, a)
	}

	policy := resolveAdmissionPolicy(config.NetworkConfig{
		MaxConns: 8,
		Admission: config.PeerAdmissionConfig{
			LowWater:      4,
			HighWater:     6,
			GracePeriod:   "100ms",
			SilencePeriod: "10s",
		},
	})
	if policy.LowWater != 4 || policy.HighWater != 6 || policy.BrowserProtectCap != 2 {
		t.Fatalf("unexpected resolved policy: low=%d high=%d browserCap=%d",
			policy.LowWater, policy.HighWater, policy.BrowserProtectCap)
	}

	cm, err := connmgr.NewConnManager(
		policy.LowWater,
		policy.HighWater,
		connmgr.WithGracePeriod(policy.GracePeriod),
		connmgr.WithSilencePeriod(policy.SilencePeriod),
	)
	if err != nil {
		t.Fatalf("NewConnManager: %v", err)
	}
	t.Cleanup(func() { _ = cm.Close() })

	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}

	hostOpts := append([]libp2p.Option{
		libp2p.ListenAddrs(listenAddrs...),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
		libp2p.ConnectionManager(cm),
		libp2p.DisableRelay(),
	}, HostTransportOptions(serverTLS)...)

	kuboNode, err := kubo.Start(ctx, kubo.Config{
		RepoPath:    filepath.Join(t.TempDir(), "kubo-repo"),
		Key:         serverKey,
		HostOptions: hostOpts,
		DHT:         kubo.DHTOff,
	})
	if err != nil {
		t.Fatalf("kubo.Start: %v", err)
	}
	t.Cleanup(func() { _ = kuboNode.Stop() })

	serverHost := kuboNode.Host()

	// Seed one raw block in Kubo's blockstore so the surviving /tls/ws browser
	// peer can prove a live Bitswap block exchange after connection-manager trim.
	blockPayload := []byte("browser-connmgr-protection-bitswap-payload-1717")
	mh, err := multihash.Sum(blockPayload, multihash.SHA2_256, -1)
	if err != nil {
		t.Fatalf("multihash.Sum: %v", err)
	}
	blockCID := cid.NewCidV1(cid.Raw, mh)
	blk, err := blocks.NewBlockWithCid(blockPayload, blockCID)
	if err != nil {
		t.Fatalf("NewBlockWithCid: %v", err)
	}
	if err := kuboNode.IPFS().Blockstore.Put(ctx, blk); err != nil {
		t.Fatalf("Blockstore.Put: %v", err)
	}

	serverHost.SetStreamHandler(echoProto, func(s network.Stream) {
		defer s.Close()
		_, _ = io.Copy(s, s)
	})

	registry := peers.NewRegistry(false, nil)
	admission := newPeerAdmissionController(policy, cm, registry)
	admission.AttachNetwork(serverHost)
	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = admission.Run(runCtx, serverHost)
	}()
	t.Cleanup(func() {
		runCancel()
		<-runDone
	})

	// Discover concrete server listen multiaddrs.
	serverAddrs := serverHost.Addrs()
	tcpAddr := findAddrMatching(serverAddrs, func(a ma.Multiaddr) bool {
		return hasMultiaddrProtocol(a, ma.P_TCP) && !isBrowserTransportAddr(a) && !hasMultiaddrProtocol(a, ma.P_TLS)
	})
	plainWSAddr := findAddrMatching(serverAddrs, func(a ma.Multiaddr) bool {
		return hasMultiaddrProtocol(a, ma.P_WS) && !hasMultiaddrProtocol(a, ma.P_TLS)
	})
	webTransportAddr := findAddrMatching(serverAddrs, func(a ma.Multiaddr) bool {
		return hasMultiaddrProtocol(a, ma.P_WEBTRANSPORT)
	})
	webRTCDirectAddr := findAddrMatching(serverAddrs, func(a ma.Multiaddr) bool {
		return hasMultiaddrProtocol(a, ma.P_WEBRTC_DIRECT)
	})
	if tcpAddr == nil || plainWSAddr == nil || webTransportAddr == nil || webRTCDirectAddr == nil {
		t.Fatalf("missing expected server listen addrs (tcp=%v ws=%v wt=%v webrtc=%v) from %v",
			tcpAddr, plainWSAddr, webTransportAddr, webRTCDirectAddr, serverAddrs)
	}
	autoTLSWSAddr, err := ma.NewMultiaddr(fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/tls/sni/peer.%s/ws", sharedPort, autoTLSDomain))
	if err != nil {
		t.Fatalf("build autotls ws addr: %v", err)
	}

	// Browser peer B1: connects over AutoTLS-shape /tls/sni/.../ws on the
	// shared TCP port AND runs a real Bitswap client.
	browserB1, err := libp2p.New(
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
		libp2p.Transport(websocket.New, websocket.WithTLSClientConfig(clientTLS)),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
	)
	if err != nil {
		t.Fatalf("create browserB1: %v", err)
	}
	t.Cleanup(func() { _ = browserB1.Close() })

	b1BSNet := bsnet.NewFromIpfsHost(browserB1)
	b1Store := blockstore.NewBlockstore(dsSync.MutexWrap(datastore.NewMapDatastore()))
	b1Bitswap := bitswapclient.New(ctx, b1BSNet, nil, b1Store)
	b1BSNet.Start(b1Bitswap)
	t.Cleanup(func() {
		b1BSNet.Stop()
		_ = b1Bitswap.Close()
	})

	if err := browserB1.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{autoTLSWSAddr}}); err != nil {
		t.Fatalf("browserB1 connect /tls/ws: %v", err)
	}
	waitCondition(t, 5*time.Second, "B1 protected", func() bool {
		return cm.IsProtected(browserB1.ID(), admissionTagBrowserTransport)
	})

	// Browser peer B2: two concurrent /ws connections sharing the same PeerID
	// (simulating two browser tabs with one persisted identity).
	b2Key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatalf("generate b2 key: %v", err)
	}
	newWSHost := func(priv crypto.PrivKey) host.Host {
		opts := []libp2p.Option{
			libp2p.NoListenAddrs,
			libp2p.DisableRelay(),
			libp2p.Transport(websocket.New),
			libp2p.Security(libp2ptls.ID, libp2ptls.New),
			libp2p.Security(noise.ID, noise.New),
		}
		if priv != nil {
			opts = append(opts, libp2p.Identity(priv))
		}
		h, err := libp2p.New(opts...)
		if err != nil {
			t.Fatalf("create ws host: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	browserB2Tab1 := newWSHost(b2Key)
	browserB2Tab2 := newWSHost(b2Key)
	if err := browserB2Tab1.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{plainWSAddr}}); err != nil {
		t.Fatalf("browserB2Tab1 connect /ws: %v", err)
	}
	if err := browserB2Tab2.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{plainWSAddr}}); err != nil {
		t.Fatalf("browserB2Tab2 connect /ws: %v", err)
	}
	waitCondition(t, 5*time.Second, "B2 protected with 2 conns", func() bool {
		return cm.IsProtected(browserB2Tab1.ID(), admissionTagBrowserTransport) &&
			len(serverHost.Network().ConnsToPeer(browserB2Tab1.ID())) == 2
	})

	// Browser peer B3: connects over /webtransport after BrowserProtectCap (2)
	// is full -> must be value-tagged (+100) without exceeding the protection cap.
	browserB3, err := libp2p.New(
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
		libp2p.Transport(webtransport.New),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
	)
	if err != nil {
		t.Fatalf("create browserB3: %v", err)
	}
	t.Cleanup(func() { _ = browserB3.Close() })
	if err := browserB3.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{webTransportAddr}}); err != nil {
		t.Fatalf("browserB3 connect /webtransport: %v", err)
	}
	waitCondition(t, 5*time.Second, "B3 tagged over cap", func() bool {
		ti := cm.GetTagInfo(browserB3.ID())
		return ti != nil && ti.Tags[admissionTagBrowserTransport] == admissionSDNPeerTagValue
	})
	if cm.IsProtected(browserB3.ID(), admissionTagBrowserTransport) {
		t.Fatalf("expected B3 to wait over BrowserProtectCap=%d, but it was already protected", policy.BrowserProtectCap)
	}
	if stats := admission.Stats(); stats.BrowserProtectedPeers != 2 || stats.BrowserTaggedPeers != 3 {
		t.Fatalf("unexpected pre-trim browser admission stats: %+v", stats)
	}

	// Flood the SAME shared TCP port with 10 plain TCP peers exceeding highWater (6).
	const tcpFloodCount = 10
	tcpPeers := make([]host.Host, 0, tcpFloodCount)
	for i := 0; i < tcpFloodCount; i++ {
		h, err := libp2p.New(
			libp2p.NoListenAddrs,
			libp2p.DisableRelay(),
			libp2p.Transport(tcp.NewTCPTransport),
			libp2p.Security(libp2ptls.ID, libp2ptls.New),
			libp2p.Security(noise.ID, noise.New),
		)
		if err != nil {
			t.Fatalf("create tcp peer %d: %v", i, err)
		}
		t.Cleanup(func() { _ = h.Close() })
		if err := h.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{tcpAddr}}); err != nil {
			t.Fatalf("tcp peer %d connect %s: %v", i, tcpAddr, err)
		}
		tcpPeers = append(tcpPeers, h)
	}

	// Verify zero TCP peers were protected or tagged as browser peers.
	for i, tp := range tcpPeers {
		if cm.IsProtected(tp.ID(), admissionTagBrowserTransport) || cm.IsProtected(tp.ID(), "") {
			t.Fatalf("tcp peer %d (%s) must not be protected", i, tp.ID())
		}
		if ti := cm.GetTagInfo(tp.ID()); ti != nil && ti.Tags[admissionTagBrowserTransport] != 0 {
			t.Fatalf("tcp peer %d (%s) must not hold browser transport tag: %+v", i, tp.ID(), ti.Tags)
		}
	}

	// Wait past the 100ms grace period and trigger a real BasicConnMgr trim.
	time.Sleep(180 * time.Millisecond)
	cm.TrimOpenConns(ctx)

	// Assert all three browser peers survived the TCP churn trim without disconnect.
	if serverHost.Network().Connectedness(browserB1.ID()) != network.Connected {
		t.Fatalf("AutoTLS /tls/ws browser B1 was disconnected by TrimOpenConns")
	}
	if serverHost.Network().Connectedness(browserB2Tab1.ID()) != network.Connected {
		t.Fatalf("plain /ws browser B2 was disconnected by TrimOpenConns")
	}
	if serverHost.Network().Connectedness(browserB3.ID()) != network.Connected {
		t.Fatalf("value-tagged /webtransport browser B3 was disconnected ahead of 0-value TCP peers")
	}

	// Assert TCP churn was trimmed down (from 10 to <= lowWater).
	survivingTCP := 0
	for _, tp := range tcpPeers {
		if serverHost.Network().Connectedness(tp.ID()) == network.Connected {
			survivingTCP++
		}
	}
	if survivingTCP >= tcpFloodCount || survivingTCP > policy.LowWater {
		t.Fatalf("expected TCP peers trimmed from %d down to <= %d, got %d surviving",
			tcpFloodCount, policy.LowWater, survivingTCP)
	}

	// Prove B1 completes BOTH a follow-up stream echo AND a real Bitswap block
	// fetch over its surviving /tls/ws connection (WithNoDial guarantees zero redial).
	stream, err := browserB1.NewStream(network.WithNoDial(ctx, "must use surviving /tls/ws conn"), serverHost.ID(), echoProto)
	if err != nil {
		t.Fatalf("browserB1 NewStream post-trim: %v", err)
	}
	wantEcho := []byte("post-trim-tls-ws-stream-ok")
	if _, err := stream.Write(wantEcho); err != nil {
		t.Fatalf("stream.Write: %v", err)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("stream.CloseWrite: %v", err)
	}
	gotEcho, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || !bytes.Equal(gotEcho, wantEcho) {
		t.Fatalf("post-trim echo mismatch: got=%q err=%v", gotEcho, err)
	}

	fetchCtx, fetchCancel := context.WithTimeout(ctx, 10*time.Second)
	gotBlock, err := b1Bitswap.GetBlock(fetchCtx, blockCID)
	fetchCancel()
	if err != nil {
		t.Fatalf("browserB1 Bitswap GetBlock post-trim: %v", err)
	}
	if !bytes.Equal(gotBlock.RawData(), blockPayload) {
		t.Fatalf("Bitswap payload mismatch: got %d bytes, want %d", len(gotBlock.RawData()), len(blockPayload))
	}

	// Multi-connection release: close 1 of B2's 2 /ws connections -> B2 must stay protected.
	if err := browserB2Tab1.Close(); err != nil {
		t.Fatalf("close browserB2Tab1: %v", err)
	}
	waitCondition(t, 5*time.Second, "B2 down to 1 conn", func() bool {
		return len(serverHost.Network().ConnsToPeer(browserB2Tab2.ID())) == 1
	})
	if !cm.IsProtected(browserB2Tab2.ID(), admissionTagBrowserTransport) {
		t.Fatalf("B2 lost protection while its second /ws connection was still open")
	}

	// Close B2's LAST /ws connection -> B2 must be cleanly unprotected (zero leak)
	// AND waiting browser B3 must be promoted into the freed protection slot.
	if err := browserB2Tab2.Close(); err != nil {
		t.Fatalf("close browserB2Tab2: %v", err)
	}
	waitCondition(t, 5*time.Second, "B2 unprotected and B3 promoted", func() bool {
		return !cm.IsProtected(browserB2Tab2.ID(), admissionTagBrowserTransport) &&
			cm.IsProtected(browserB3.ID(), admissionTagBrowserTransport)
	})
	if cm.IsProtected(browserB2Tab2.ID(), "") {
		t.Fatalf("B2 leaked ConnMgr protection after closing all browser connections")
	}

	// Close remaining browser peers B1 and B3 -> zero leaked protection or tags.
	_ = browserB1.Close()
	_ = browserB3.Close()
	waitCondition(t, 5*time.Second, "all browser protections released", func() bool {
		st := admission.Stats()
		return !cm.IsProtected(browserB1.ID(), admissionTagBrowserTransport) &&
			!cm.IsProtected(browserB3.ID(), admissionTagBrowserTransport) &&
			st.BrowserProtectedPeers == 0 &&
			st.BrowserTaggedPeers == 0 &&
			st.ProtectedPeers == 0
	})

	// WebRTC Direct (/webrtc-direct) inbound peer whose RemoteMultiaddr has
	// only /udp must still be protected via LocalMultiaddr and cleanly released
	// while preserving any independent protection tag (sdn-auth-org-peer).
	browserRTC, err := libp2p.New(
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
		libp2p.Transport(libp2pwebrtc.New),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
	)
	if err != nil {
		t.Fatalf("create browserRTC: %v", err)
	}
	t.Cleanup(func() { _ = browserRTC.Close() })
	admission.ProtectAuthenticatedPeer(browserRTC.ID())
	if err := browserRTC.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: []ma.Multiaddr{webRTCDirectAddr}}); err != nil {
		t.Fatalf("browserRTC connect /webrtc-direct: %v", err)
	}
	waitCondition(t, 5*time.Second, "browserRTC protected", func() bool {
		return cm.IsProtected(browserRTC.ID(), admissionTagBrowserTransport) &&
			cm.IsProtected(browserRTC.ID(), admissionTagAuthOrgPeer)
	})
	_ = browserRTC.Close()
	waitCondition(t, 5*time.Second, "browserRTC browser tag released while auth tag retained", func() bool {
		st := admission.Stats()
		return !cm.IsProtected(browserRTC.ID(), admissionTagBrowserTransport) &&
			cm.IsProtected(browserRTC.ID(), admissionTagAuthOrgPeer) &&
			st.BrowserProtectedPeers == 0 &&
			st.ProtectedPeers == 1
	})
	admission.UnprotectAuthenticatedPeer(browserRTC.ID())
	if cm.IsProtected(browserRTC.ID(), "") || admission.Stats().ProtectedPeers != 0 {
		t.Fatalf("browserRTC failed to release auth protection cleanly: protected=%v stats=%+v",
			cm.IsProtected(browserRTC.ID(), ""), admission.Stats())
	}

	// Outbound dial from the node to a remote /ws listener must NOT be protected.
	remoteWS, err := libp2p.New(
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0/ws"),
		libp2p.DisableRelay(),
		libp2p.Transport(websocket.New),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
	)
	if err != nil {
		t.Fatalf("create remoteWS: %v", err)
	}
	t.Cleanup(func() { _ = remoteWS.Close() })
	if err := serverHost.Connect(ctx, peer.AddrInfo{ID: remoteWS.ID(), Addrs: remoteWS.Addrs()}); err != nil {
		t.Fatalf("serverHost outbound connect remoteWS: %v", err)
	}
	if cm.IsProtected(remoteWS.ID(), admissionTagBrowserTransport) {
		t.Fatalf("outbound dial to remote /ws listener %s must not receive inbound browser protection", remoteWS.ID())
	}
	if st := admission.Stats(); st.BrowserProtectedPeers != 0 || st.BrowserTaggedPeers != 0 {
		t.Fatalf("outbound dial polluted browser admission stats: %+v", st)
	}
}
