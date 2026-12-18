package peers

import (
	"github.com/libp2p/go-libp2p/core/peer"
)

// Test peer IDs (using valid base58 encoded Ed25519 peer IDs)
var (
	testPeerID1, _ = peer.Decode("12D3KooWDpJ7As7BWAwRMfu1VU2WCqNjvq387JEYKDBj4kx6nXTN")
	testPeerID2, _ = peer.Decode("12D3KooWNvSZnPi3RrhrTwEY4LuuBeB6K6facKUCJcyWG1aoDd2p")
	testPeerID3, _ = peer.Decode("12D3KooWP5MYTnN8DcQDw7aDUFZY2vQAhvMwZZZ1XN3U9Wh3mJUW")
)
