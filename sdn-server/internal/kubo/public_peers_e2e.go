//go:build sdn_e2e_public_peers

package kubo

import (
	"runtime"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
)

// A build whose Bitswap knows every peer by a public address, for the
// publication real-daemon tests; no release build carries this tag. Bitswap's
// broadcast control asks every loopback or LAN peer for a block, so two
// daemons on one machine fetch from each other where two hosts do not. (The
// setting that ends this exemption, BroadcastControl.LocalPeers, makes boxo
// 0.43 dereference a nil host.) Only Bitswap's peer manager sees the public
// address: everything else dials the addresses the peerstore holds.
func (h *bitswapHost) Peerstore() peerstore.Peerstore {
	ps := h.Host.Peerstore()
	var pc [1]uintptr
	if runtime.Callers(2, pc[:]) == 1 {
		if caller, _ := runtime.CallersFrames(pc[:]).Next(); strings.Contains(caller.Function, "/bitswap/client/internal/peermanager.") {
			return publicPeerstore{ps}
		}
	}
	return ps
}

type publicPeerstore struct{ peerstore.Peerstore }

func (publicPeerstore) Addrs(peer.ID) []ma.Multiaddr {
	return []ma.Multiaddr{ma.StringCast("/ip4/203.0.113.7/tcp/4001")}
}
