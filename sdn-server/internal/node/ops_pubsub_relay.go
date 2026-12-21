package node

import (
	"context"
	"regexp"
	"strings"
	"sync"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"
)

const (
	maxRelayedOpsTopics   = 256
	opsRelayEventBufDepth = 512
)

var relayableOpsOrChannelTopic = regexp.MustCompile(`^/spacedatanetwork/(channels/[A-Za-z0-9._-]{1,128}/(chat|presence)|ops/[A-Za-z0-9._-]{1,128}/(clock|presence|tracks|sig|signal|orders|cot|adjudication|belief/[A-Za-z0-9._-]{1,64}))$`)

func isRelayableOpsOrChannelTopic(topic string) bool {
	return relayableOpsOrChannelTopic.MatchString(strings.TrimSpace(topic))
}

type opsRelayEvent struct {
	peer         peer.ID
	topic        string
	subscribe    bool
	disconnected bool
}

type relayedOpsTopic struct {
	topic  *pubsub.Topic
	cancel pubsub.RelayCancelFunc
	peers  map[peer.ID]struct{}
}

// opsPubSubRelay is an application-blind GossipSub topic relay connector
// (#2797): when connected browser or leaf peers subscribe to a validated
// `/spacedatanetwork/channels/*` or `/spacedatanetwork/ops/*` topic, this node
// joins the topic in GossipSub Relay mode so signed messages forward between
// subscribed peers without inspecting or persisting payloads, and leaves the
// topic automatically once the last subscriber unsubscribes or disconnects.
type opsPubSubRelay struct {
	ctx    context.Context
	events chan opsRelayEvent

	mu      sync.Mutex
	started bool
	ps      *pubsub.PubSub
}

func newOpsPubSubRelay(ctx context.Context) *opsPubSubRelay {
	return &opsPubSubRelay{
		ctx:    ctx,
		events: make(chan opsRelayEvent, opsRelayEventBufDepth),
	}
}

// Start binds the relay worker to ps and begins processing peer subscription events.
func (r *opsPubSubRelay) Start(ps *pubsub.PubSub) {
	if r == nil || ps == nil {
		return
	}
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.ps = ps
	r.started = true
	r.mu.Unlock()
	go r.run(ps)
}

func (r *opsPubSubRelay) enqueue(ev opsRelayEvent) {
	if r == nil {
		return
	}
	select {
	case r.events <- ev:
	default:
		// Never block the GossipSub event loop.
	}
}

func (r *opsPubSubRelay) run(ps *pubsub.PubSub) {
	active := make(map[string]*relayedOpsTopic)
	defer func() {
		for name, entry := range active {
			if entry.cancel != nil {
				entry.cancel()
			}
			if entry.topic != nil {
				_ = entry.topic.Close()
			}
			delete(active, name)
		}
	}()

	removePeerFromTopic := func(name string, p peer.ID) {
		entry, ok := active[name]
		if !ok {
			return
		}
		delete(entry.peers, p)
		if len(entry.peers) == 0 {
			if entry.cancel != nil {
				entry.cancel()
			}
			if entry.topic != nil {
				_ = entry.topic.Close()
			}
			delete(active, name)
		}
	}

	for {
		select {
		case <-r.ctx.Done():
			return
		case ev := <-r.events:
			if ev.disconnected {
				for name := range active {
					removePeerFromTopic(name, ev.peer)
				}
				continue
			}
			if ev.topic == "" || ev.peer == "" {
				continue
			}
			if !ev.subscribe {
				removePeerFromTopic(ev.topic, ev.peer)
				continue
			}
			entry, ok := active[ev.topic]
			if !ok {
				if len(active) >= maxRelayedOpsTopics {
					continue
				}
				joined, err := ps.Join(ev.topic)
				if err != nil {
					continue
				}
				cancel, err := joined.Relay()
				if err != nil {
					_ = joined.Close()
					continue
				}
				entry = &relayedOpsTopic{
					topic:  joined,
					cancel: cancel,
					peers:  make(map[peer.ID]struct{}),
				}
				active[ev.topic] = entry
			}
			entry.peers[ev.peer] = struct{}{}
		}
	}
}

// pubsub.RawTracer implementation — strictly non-blocking.
func (r *opsPubSubRelay) OnNewOutboundStream(peer.ID, libp2pprotocol.ID) {}
func (r *opsPubSubRelay) OnClosedOutboundStream(p peer.ID) {
	r.enqueue(opsRelayEvent{peer: p, disconnected: true})
}
func (r *opsPubSubRelay) Join(string)                          {}
func (r *opsPubSubRelay) Leave(string)                         {}
func (r *opsPubSubRelay) Graft(peer.ID, string)                {}
func (r *opsPubSubRelay) Prune(peer.ID, string)                {}
func (r *opsPubSubRelay) ValidateMessage(*pubsub.Message)      {}
func (r *opsPubSubRelay) DeliverMessage(*pubsub.Message)       {}
func (r *opsPubSubRelay) RejectMessage(*pubsub.Message, string) {}
func (r *opsPubSubRelay) DuplicateMessage(*pubsub.Message)     {}
func (r *opsPubSubRelay) ThrottlePeer(peer.ID)                 {}
func (r *opsPubSubRelay) SendRPC(*pubsub.RPC, peer.ID)         {}
func (r *opsPubSubRelay) DropRPC(*pubsub.RPC, peer.ID)         {}
func (r *opsPubSubRelay) UndeliverableMessage(*pubsub.Message) {}

func (r *opsPubSubRelay) RecvRPC(rpc *pubsub.RPC) {
	if r == nil || rpc == nil {
		return
	}
	from := rpc.From()
	if from == "" {
		return
	}
	for _, sub := range rpc.GetSubscriptions() {
		if sub == nil {
			continue
		}
		topic := strings.TrimSpace(sub.GetTopicid())
		if !isRelayableOpsOrChannelTopic(topic) {
			continue
		}
		r.enqueue(opsRelayEvent{
			peer:      from,
			topic:     topic,
			subscribe: sub.GetSubscribe(),
		})
	}
}
