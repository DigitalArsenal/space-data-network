package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

var (
	ErrChannelKeyNotFound   = errors.New("api: private channel content key unavailable")
	ErrRecipientKeyNotFound = errors.New("api: recipient PQ encryption key not registered")
	ErrChannelKeyRevoked    = errors.New("api: subject entitlement revoked for private channel key unwrap")
)

type channelKeyRecord struct {
	ContentKeyID string
	KeyEpoch     string
	KeyBytes     []byte // 32-byte AES-256-GCM channel content key
}

// PQChannelKeyEnvelopeProvider implements PrivateChannelKeyEnvelopeProvider for
// POST /api/v1/channels/{id}/key-unwrap (#3359, T-07), wrapping the channel's
// current epoch AES-256-GCM content key using hybrid post-quantum
// X25519+ML-KEM-768 (pqcrypto.EciesPQEncrypt) exclusively for entitled subjects.
type PQChannelKeyEnvelopeProvider struct {
	mu              sync.RWMutex
	channelKeys     map[string]channelKeyRecord // channelID -> active epoch key
	recipientPQPubs map[string][]byte           // recipientKeyID -> 1216-byte X25519+ML-KEM-768 pubkey
	entitlementFn   func(channelID, subject, grantID string) bool
}

// NewPQChannelKeyEnvelopeProvider creates a PQ channel key-unwrap provider.
// entitlementFn, when non-nil, enforces live $ACL / $OGR group authorization
// on every unwrap request (failing closed when it returns false).
func NewPQChannelKeyEnvelopeProvider(entitlementFn func(channelID, subject, grantID string) bool) *PQChannelKeyEnvelopeProvider {
	return &PQChannelKeyEnvelopeProvider{
		channelKeys:     make(map[string]channelKeyRecord),
		recipientPQPubs: make(map[string][]byte),
		entitlementFn:   entitlementFn,
	}
}

// SetChannelKey installs or rotates the 32-byte content key for channelID.
func (p *PQChannelKeyEnvelopeProvider) SetChannelKey(channelID, contentKeyID, keyEpoch string, keyBytes []byte) error {
	if len(keyBytes) != 32 {
		return fmt.Errorf("api: channel content key must be 32 bytes, got %d", len(keyBytes))
	}
	p.mu.Lock()
	p.channelKeys[strings.TrimSpace(channelID)] = channelKeyRecord{
		ContentKeyID: strings.TrimSpace(contentKeyID),
		KeyEpoch:     strings.TrimSpace(keyEpoch),
		KeyBytes:     append([]byte(nil), keyBytes...),
	}
	p.mu.Unlock()
	return nil
}

// RegisterRecipientPQKey binds recipientKeyID to a 1216-byte hybrid
// X25519+ML-KEM-768 encryption public key.
func (p *PQChannelKeyEnvelopeProvider) RegisterRecipientPQKey(recipientKeyID string, pqPub []byte) error {
	if len(pqPub) != pqcrypto.HybridPublicKeySize {
		return fmt.Errorf("api: recipient PQ pubkey must be %d bytes, got %d", pqcrypto.HybridPublicKeySize, len(pqPub))
	}
	p.mu.Lock()
	p.recipientPQPubs[strings.TrimSpace(recipientKeyID)] = append([]byte(nil), pqPub...)
	p.mu.Unlock()
	return nil
}

// GetPrivateChannelKeyEnvelope seals the channel's active content key for the
// verified requester using hybrid X25519+ML-KEM-768.
func (p *PQChannelKeyEnvelopeProvider) GetPrivateChannelKeyEnvelope(req PrivateChannelKeyEnvelopeRequest) (PrivateChannelKeyEnvelope, error) {
	if p.entitlementFn != nil && !p.entitlementFn(req.Channel.ChannelID, req.Subject, req.GrantID) {
		return PrivateChannelKeyEnvelope{}, ErrChannelKeyRevoked
	}

	p.mu.RLock()
	ck, hasKey := p.channelKeys[strings.TrimSpace(req.Channel.ChannelID)]
	pub, hasPub := p.recipientPQPubs[strings.TrimSpace(req.RecipientKeyID)]
	p.mu.RUnlock()

	if !hasKey || ck.ContentKeyID != strings.TrimSpace(req.ContentKeyID) {
		return PrivateChannelKeyEnvelope{}, ErrChannelKeyNotFound
	}
	if !hasPub {
		return PrivateChannelKeyEnvelope{}, ErrRecipientKeyNotFound
	}

	aad := []byte(fmt.Sprintf("sdn-channel-key-unwrap-v1|%s|%s|%s|%s",
		req.Channel.ChannelID, ck.ContentKeyID, ck.KeyEpoch, strings.TrimSpace(req.RecipientKeyID)))
	wrapped, err := pqcrypto.EciesPQEncrypt(pub, aad, ck.KeyBytes)
	if err != nil {
		return PrivateChannelKeyEnvelope{}, fmt.Errorf("api: PQ channel key wrap: %w", err)
	}
	sum := sha256.Sum256(wrapped)
	return PrivateChannelKeyEnvelope{
		ContentKeyID:       ck.ContentKeyID,
		RecipientKeyID:     strings.TrimSpace(req.RecipientKeyID),
		KeyEpoch:           ck.KeyEpoch,
		Algorithm:          "X25519+ML-KEM-768/AES-256-GCM",
		WrappedKeyEnvelope: wrapped,
		EnvelopeCID:        "pqenv-" + hex.EncodeToString(sum[:16]),
	}, nil
}

// RegisterVerifiedPrivateMetadata registers verified encrypted channel metadata
// so POST /api/v1/channels/{id}/key-unwrap can serve PQ-wrapped keys.
func (h *ChannelHandler) RegisterVerifiedPrivateMetadata(meta channels.VerifiedMetadata) {
	if h == nil || h.metadata == nil {
		return
	}
	h.metadata.RecordRestored(meta)
}

// IssueChannelGrant programmatically issues a scoped channel access grant.
func (h *ChannelHandler) IssueChannelGrant(req channels.ChannelGrantIssueRequest) (channels.ChannelGrant, error) {
	if h == nil || h.grants == nil {
		return channels.ChannelGrant{}, fmt.Errorf("api: channel grant registry unavailable")
	}
	return h.grants.Issue(req)
}
