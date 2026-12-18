package main

import (
	libp2phost "github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

type fakeProviderDescriptorSource struct {
	host             libp2phost.Host
	peer             peer.ID
	addrs            []multiaddr.Multiaddr
	epmService       *epm.Service
	grantVerifierHex string
}

func (f fakeProviderDescriptorSource) PeerID() peer.ID {
	return f.peer
}

func (f fakeProviderDescriptorSource) ListenAddrs() []multiaddr.Multiaddr {
	return append([]multiaddr.Multiaddr(nil), f.addrs...)
}

func (f fakeProviderDescriptorSource) Host() libp2phost.Host {
	return f.host
}

func (f fakeProviderDescriptorSource) GrantVerifierPublicKeyHex() string {
	return f.grantVerifierHex
}

func (f fakeProviderDescriptorSource) EPMService() *epm.Service {
	return f.epmService
}
