package tlsmgr

// Live handshakes for the post-quantum TLS policy (#1629): the node's TLS
// (admin HTTPS and the libp2p secure-WebSocket listener) negotiates TLS 1.3
// with X25519MLKEM768 and nothing else; libp2p's own TLS security transport
// negotiates X25519MLKEM768 between two nodes. The libp2p PeerID stays a
// secp256k1 key — only the key exchange is post-quantum.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
)

// selfSignedCert is built at runtime; no key material is committed.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "sdn.test"},
		DNSNames:     []string{"sdn.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// handshake runs one TLS handshake over loopback TCP and returns the
// client-side state or the client error.
func handshake(t *testing.T, server, client *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.(*tls.Conn).Handshake()
	}()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), client)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer conn.Close()
	return conn.ConnectionState(), nil
}

func TestManagerTLSIsTLS13WithX25519MLKEM768Only(t *testing.T) {
	cert := selfSignedCert(t)
	m := &Manager{mode: ModeStatic, staticCert: &cert}
	server := m.TLSConfig()
	if server.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %x, want TLS 1.3", server.MinVersion)
	}
	if len(server.CurvePreferences) != 1 || server.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("CurvePreferences = %v, want [X25519MLKEM768]", server.CurvePreferences)
	}

	// A post-quantum client: the live handshake reports X25519MLKEM768.
	state, err := handshake(t, server, ApplyPQPolicy(&tls.Config{InsecureSkipVerify: true, ServerName: "sdn.test"}))
	if err != nil {
		t.Fatalf("PQ client: %v", err)
	}
	if state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("negotiated version %x curve %v, want TLS 1.3 / X25519MLKEM768", state.Version, state.CurveID)
	}

	// A default Go client (which also offers classical groups) still lands on
	// the hybrid group, because the server accepts nothing else.
	state, err = handshake(t, server, &tls.Config{InsecureSkipVerify: true, ServerName: "sdn.test"})
	if err != nil || state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("default client: curve %v err %v", state.CurveID, err)
	}

	// TLS 1.2 is refused.
	if _, err := handshake(t, server, &tls.Config{InsecureSkipVerify: true, ServerName: "sdn.test", MaxVersion: tls.VersionTLS12}); err == nil {
		t.Fatal("a TLS 1.2 client completed a handshake")
	}
	// A classical-only TLS 1.3 client (X25519 alone) is refused.
	if _, err := handshake(t, server, &tls.Config{InsecureSkipVerify: true, ServerName: "sdn.test", CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}); err == nil {
		t.Fatal("a classical-only client completed a handshake")
	}
}

// libp2p's TLS security transport between two nodes: the node identity key
// (and so the PeerID) is secp256k1, and the key exchange Go negotiates is
// X25519MLKEM768.
func TestLibp2pTLSNegotiatesX25519MLKEM768(t *testing.T) {
	newID := func() (*libp2ptls.Identity, peer.ID) {
		priv, _, err := libp2pcrypto.GenerateSecp256k1Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		id, err := libp2ptls.NewIdentity(priv)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := peer.IDFromPrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		return id, pid
	}
	serverID, serverPeer := newID()
	clientID, _ := newID()

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	serverCfg, _ := serverID.ConfigForPeer("")
	clientCfg, keyCh := clientID.ConfigForPeer(serverPeer)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srvErr := make(chan error, 1)
	go func() { srvErr <- tls.Server(a, serverCfg).HandshakeContext(ctx) }()
	client := tls.Client(b, clientCfg)
	if err := client.HandshakeContext(ctx); err != nil {
		t.Fatalf("libp2p TLS client handshake: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("libp2p TLS server handshake: %v", err)
	}
	remote := <-keyCh
	if remote.Type() != libp2pcrypto.Secp256k1 {
		t.Fatalf("remote identity key type %v, want secp256k1 (the PeerID does not change)", remote.Type())
	}
	state := client.ConnectionState()
	if state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("libp2p TLS negotiated version %x curve %v, want TLS 1.3 / X25519MLKEM768", state.Version, state.CurveID)
	}
}
