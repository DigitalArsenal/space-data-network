package api

import (
	"context"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
)

// fakePublisher implements topicPublisher for tests.
type fakePublisher struct {
	lastSchema string
	lastTopic  string
	lastData   []byte
	err        error
}

func (f *fakePublisher) Publish(schema string, data []byte) error {
	f.lastSchema = schema
	f.lastTopic = sdnpubsub.TopicName(schema)
	f.lastData = data
	return f.err
}

func (f *fakePublisher) PublishToTopic(_ context.Context, topic string, data []byte) error {
	f.lastTopic = topic
	f.lastData = data
	return f.err
}

// newTestCoreAPIHandler creates a CoreAPIHandler with no real libp2p or node
// dependencies, using an in-memory store.
func newTestCoreAPIHandler(t *testing.T) (*CoreAPIHandler, *fakePublisher) {
	t.Helper()
	store, _, validator := newDataAPITestStoreWithBasePath(t)
	pub := &fakePublisher{}
	h := &CoreAPIHandler{
		peerID:      peer.ID("12D3KooWTestPeerID"),
		h2pHost:     nil, // tested in peer-specific tests
		pubsubSvc:   nil,
		publisher:   pub,
		store:       store,
		validator:   validator,
		cfg:         nil,
		authHandler: nil,
		rl:          newRateLimiter(),
		listenAddrs: func() []multiaddr.Multiaddr {
			ma, _ := multiaddr.NewMultiaddr("/ip4/127.0.0.1/tcp/5000")
			return []multiaddr.Multiaddr{ma}
		},
	}
	return h, pub
}
