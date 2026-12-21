package routing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

const (
	// AccountRoutingProtocolID is the libp2p stream protocol for binary signed
	// $QRP account routing shard publication and home-node discovery (#3357).
	AccountRoutingProtocolID = protocol.ID("/space-data-network/account-routing/1.0.0")

	routingOpPublish = "publish-routing-shard"
	routingOpLookup  = "lookup-routing-tag"

	qrpRoutingSigDomain    = "SDN-QRP-ROUTING-V1\x00"
	defaultMaxTagsPerNode  = 10000
	defaultMaxFrameBytes   = 256 * 1024
	defaultReplyTTL        = 5 * time.Minute
	routingStreamDeadline  = 10 * time.Second
)

var (
	ErrQRPSignatureInvalid = errors.New("routing: signed $QRP signature invalid")
	ErrQRPExpired          = errors.New("routing: signed $QRP frame expired")
	ErrQRPNonceMismatch    = errors.New("routing: signed $QRP nonce mismatch")
)

// EPMResolver resolves a verified $EPM payload by its CID so the backbone
// router can cryptographically verify every UserSignedRoutingLease.
type EPMResolver func(ctx context.Context, epmCID string) ([]byte, error)

// Signer signs canonical $QRP routing frames for a backbone node or full node.
type Signer struct {
	Algorithm   string
	Ed25519Priv ed25519.PrivateKey
	MLDSA65Seed []byte
}

// Sign computes a signature over canonicalPayload.
func (s Signer) Sign(canonicalPayload []byte) ([]byte, string, error) {
	alg := strings.ToLower(strings.TrimSpace(s.Algorithm))
	switch {
	case len(s.MLDSA65Seed) == pqcrypto.MLDSASeedSize && (alg == "" || alg == "ml-dsa-65"):
		sig, err := pqcrypto.MLDSA65Sign(s.MLDSA65Seed, canonicalPayload)
		return sig, "ml-dsa-65", err
	case len(s.Ed25519Priv) == ed25519.PrivateKeySize && (alg == "" || alg == "ed25519"):
		return ed25519.Sign(s.Ed25519Priv, canonicalPayload), "ed25519", nil
	default:
		return nil, "", errors.New("routing: signer missing usable ed25519 or ml-dsa-65 key")
	}
}

// RoutingRecord is a verified routing table entry stored on a backbone router.
type RoutingRecord struct {
	Tag            []byte
	LeaseBytes     []byte
	Lease          *UserSignedRoutingLease
	HomeNodeEPMCID string
	Multiaddrs     []string
	PublisherPeer  string
	UpdatedAtMs    int64
}

// BackboneRouter maintains lease-authenticated account routing shards and
// answers signed binary $QRP discovery lookups over
// `/space-data-network/account-routing/1.0.0`. Bootstrap/backbone routers exit
// the data path immediately after returning the signed home-node handoff.
type BackboneRouter struct {
	mu             sync.RWMutex
	peerID         peer.ID
	signer         Signer
	epmResolver    EPMResolver
	maxTagsPerNode int
	replyTTL       time.Duration
	nowFn          func() time.Time

	// byTag maps hex(tag) -> homeNodeEPMCID -> *RoutingRecord
	byTag          map[string]map[string]*RoutingRecord
	// nodeTagCounts tracks unique (tagHex, homeNodeEPMCID) entries per publisher peer
	nodeEntries    map[string]map[string]struct{}
	// maxSeqByUser tracks the highest verified LeaseSeq per userEPMCID (anti-rollback)
	maxSeqByUser   map[string]uint64
}

// BackboneConfig configures a BackboneRouter.
type BackboneConfig struct {
	PeerID         peer.ID
	Signer         Signer
	EPMResolver    EPMResolver
	MaxTagsPerNode int
	ReplyTTL       time.Duration
	Now            func() time.Time
}

// NewBackboneRouter constructs a lease-authenticated account routing backbone.
func NewBackboneRouter(cfg BackboneConfig) *BackboneRouter {
	maxTags := cfg.MaxTagsPerNode
	if maxTags <= 0 {
		maxTags = defaultMaxTagsPerNode
	}
	ttl := cfg.ReplyTTL
	if ttl <= 0 {
		ttl = defaultReplyTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &BackboneRouter{
		peerID:         cfg.PeerID,
		signer:         cfg.Signer,
		epmResolver:    cfg.EPMResolver,
		maxTagsPerNode: maxTags,
		replyTTL:       ttl,
		nowFn:          nowFn,
		byTag:          make(map[string]map[string]*RoutingRecord),
		nodeEntries:    make(map[string]map[string]struct{}),
		maxSeqByUser:   make(map[string]uint64),
	}
}

// RegisterProtocol registers `/space-data-network/account-routing/1.0.0` on h.
func (r *BackboneRouter) RegisterProtocol(h host.Host) {
	if r == nil || h == nil {
		return
	}
	h.SetStreamHandler(AccountRoutingProtocolID, r.handleStream)
}

// CanonicalQRPRoutingPayload computes the deterministic signed payload covering
// a signed $QRP routing request or reply (excluding SIGNATURE itself).
func CanonicalQRPRoutingPayload(
	kind int8,
	status int8,
	producerPeerID string,
	schemaName string,
	tags []syncwire.QRPRoutingTagField,
	nonce []byte,
	expiresAtMs uint64,
	sigAlg string,
) []byte {
	var buf bytes.Buffer
	buf.WriteString(qrpRoutingSigDomain)
	buf.WriteString(strconv.Itoa(int(kind)))
	buf.WriteByte(0)
	buf.WriteString(strconv.Itoa(int(status)))
	buf.WriteByte(0)
	buf.WriteString(strings.TrimSpace(producerPeerID))
	buf.WriteByte(0)
	buf.WriteString(strings.TrimSpace(schemaName))
	buf.WriteByte(0)
	buf.WriteString(hex.EncodeToString(nonce))
	buf.WriteByte(0)
	buf.WriteString(strconv.FormatUint(expiresAtMs, 10))
	buf.WriteByte(0)
	buf.WriteString(strings.ToLower(strings.TrimSpace(sigAlg)))
	for _, t := range tags {
		buf.WriteByte(0)
		buf.WriteString(hex.EncodeToString(t.Tag))
		buf.WriteByte(0)
		leaseHash := sha256.Sum256(t.LeaseBytes)
		buf.WriteString(hex.EncodeToString(leaseHash[:]))
		buf.WriteByte(0)
		buf.WriteString(strings.TrimSpace(t.HomeNodeEPMCID))
		for _, ma := range t.Multiaddrs {
			buf.WriteByte(0)
			buf.WriteString(strings.TrimSpace(ma))
		}
	}
	return buf.Bytes()
}

// ExtractQRPRoutingTags reads every QRPRoutingTag from a parsed $QRP frame.
func ExtractQRPRoutingTags(q *QRP.QRP) []syncwire.QRPRoutingTagField {
	if q == nil || q.ROUTING_TAGSLength() == 0 {
		return nil
	}
	out := make([]syncwire.QRPRoutingTagField, 0, q.ROUTING_TAGSLength())
	var item QRP.QRPRoutingTag
	for i := 0; i < q.ROUTING_TAGSLength(); i++ {
		if !q.ROUTING_TAGS(&item, i) {
			continue
		}
		entry := syncwire.QRPRoutingTagField{
			Tag:            append([]byte(nil), item.TAGBytes()...),
			LeaseBytes:     append([]byte(nil), item.LEASE_BYTESBytes()...),
			HomeNodeEPMCID: strings.TrimSpace(string(item.HOME_NODE_EPM_CID())),
		}
		if n := item.MULTIADDRSLength(); n > 0 {
			entry.Multiaddrs = make([]string, 0, n)
			for j := 0; j < n; j++ {
				if addr := strings.TrimSpace(string(item.MULTIADDRS(j))); addr != "" {
					entry.Multiaddrs = append(entry.Multiaddrs, addr)
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// VerifySignedQRP verifies expiry, optional expected nonce, and detached
// signature on a parsed $QRP routing frame against signerEPMBytes.
func VerifySignedQRP(q *QRP.QRP, signerEPMBytes []byte, expectedNonce []byte, now time.Time) error {
	if q == nil {
		return ErrQRPSignatureInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if exp := q.EXPIRES_AT_MS(); exp == 0 || uint64(now.UnixMilli()) > exp {
		return ErrQRPExpired
	}
	nonce := q.NONCEBytes()
	if len(expectedNonce) > 0 && !bytes.Equal(nonce, expectedNonce) {
		return ErrQRPNonceMismatch
	}
	sig := q.SIGNATUREBytes()
	if len(sig) == 0 {
		return ErrQRPSignatureInvalid
	}
	sigAlg := strings.ToLower(strings.TrimSpace(string(q.SIGNATURE_ALGORITHM())))
	tags := ExtractQRPRoutingTags(q)
	payload := CanonicalQRPRoutingPayload(
		int8(q.KIND()),
		int8(q.STATUS()),
		string(q.PRODUCER_PEER_ID()),
		string(q.SCHEMA_NAME()),
		tags,
		nonce,
		q.EXPIRES_AT_MS(),
		sigAlg,
	)
	if err := epm.VerifyDetachedSignature(signerEPMBytes, payload, sig); err != nil {
		return fmt.Errorf("%w: %v", ErrQRPSignatureInvalid, err)
	}
	return nil
}

// PublishShard verifies and admits a batch of routing entries from publisherPeer.
// Every single entry MUST carry a valid non-expired UserSignedRoutingLease
// verifiable against the user's $EPM, a non-email opaque binary tag, and a
// HomeNodeEPMCID authorized by that lease (primary or fallback). Exceeding the
// publisher node's tag quota fails closed (T-02).
func (r *BackboneRouter) PublishShard(
	ctx context.Context,
	publisherPeer string,
	entries []syncwire.QRPRoutingTagField,
) (int, error) {
	if r == nil {
		return 0, errors.New("routing: nil backbone router")
	}
	publisherPeer = strings.TrimSpace(publisherPeer)
	if publisherPeer == "" {
		return 0, errors.New("routing: publisher peer required")
	}
	if len(entries) == 0 {
		return 0, errors.New("routing: empty routing shard")
	}
	if r.epmResolver == nil {
		return 0, errors.New("routing: EPM resolver not configured")
	}
	now := r.nowFn()

	// Stage 1: verify every single entry before mutating routing state (atomic).
	verified := make([]*RoutingRecord, 0, len(entries))
	for i, entry := range entries {
		if err := ValidateRoutingTag(entry.Tag); err != nil {
			return 0, fmt.Errorf("entry %d: %w", i, err)
		}
		if len(entry.LeaseBytes) == 0 {
			return 0, fmt.Errorf("entry %d: %w: missing lease bytes", i, ErrInvalidLease)
		}
		lease, err := UnmarshalRoutingLease(entry.LeaseBytes)
		if err != nil {
			return 0, fmt.Errorf("entry %d: %w", i, err)
		}
		userEPMBytes, err := r.epmResolver(ctx, lease.UserEPMCID)
		if err != nil || len(userEPMBytes) == 0 {
			return 0, fmt.Errorf("entry %d: resolve user EPM %s: %w", i, lease.UserEPMCID, ErrLeaseSignature)
		}
		if err := lease.VerifyAgainstUserEPM(userEPMBytes, now); err != nil {
			return 0, fmt.Errorf("entry %d: %w", i, err)
		}
		homeCID := strings.TrimSpace(entry.HomeNodeEPMCID)
		if homeCID == "" {
			homeCID = lease.HomeNodeEPMCID
		}
		if !leaseAuthorizesHomeNode(lease, homeCID) {
			return 0, fmt.Errorf("entry %d: %w: home node %s not authorized by user lease", i, ErrLeaseSignature, homeCID)
		}
		verified = append(verified, &RoutingRecord{
			Tag:            append([]byte(nil), entry.Tag...),
			LeaseBytes:     append([]byte(nil), entry.LeaseBytes...),
			Lease:          lease,
			HomeNodeEPMCID: homeCID,
			Multiaddrs:     append([]string(nil), entry.Multiaddrs...),
			PublisherPeer:  publisherPeer,
			UpdatedAtMs:    now.UnixMilli(),
		})
	}

	// Stage 2: enforce anti-rollback + per-node quota and commit atomically.
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.nodeEntries[publisherPeer] == nil {
		r.nodeEntries[publisherPeer] = make(map[string]struct{})
	}
	existingNodeKeys := r.nodeEntries[publisherPeer]
	newNodeKeys := make(map[string]struct{})

	for _, rec := range verified {
		if prevSeq := r.maxSeqByUser[rec.Lease.UserEPMCID]; prevSeq > 0 && rec.Lease.LeaseSeq < prevSeq {
			return 0, fmt.Errorf("%w: user %s lease_seq %d < %d", ErrLeaseRollback, rec.Lease.UserEPMCID, rec.Lease.LeaseSeq, prevSeq)
		}
		key := hex.EncodeToString(rec.Tag) + "|" + rec.HomeNodeEPMCID
		if _, exists := existingNodeKeys[key]; !exists {
			newNodeKeys[key] = struct{}{}
		}
	}
	if len(existingNodeKeys)+len(newNodeKeys) > r.maxTagsPerNode {
		return 0, fmt.Errorf("%w: peer %s has %d + %d > max %d", ErrTagQuotaExceeded, publisherPeer, len(existingNodeKeys), len(newNodeKeys), r.maxTagsPerNode)
	}

	for _, rec := range verified {
		tagHex := hex.EncodeToString(rec.Tag)
		if r.byTag[tagHex] == nil {
			r.byTag[tagHex] = make(map[string]*RoutingRecord)
		}
		// If lease_seq strictly increased for this user, prune stale entries for
		// nodes no longer authorized by the newer lease.
		if rec.Lease.LeaseSeq > r.maxSeqByUser[rec.Lease.UserEPMCID] {
			for existingHome, existingRec := range r.byTag[tagHex] {
				if existingRec.Lease.UserEPMCID == rec.Lease.UserEPMCID && !leaseAuthorizesHomeNode(rec.Lease, existingHome) {
					delete(r.byTag[tagHex], existingHome)
					if ownerSet := r.nodeEntries[existingRec.PublisherPeer]; ownerSet != nil {
						delete(ownerSet, tagHex+"|"+existingHome)
					}
				}
			}
			r.maxSeqByUser[rec.Lease.UserEPMCID] = rec.Lease.LeaseSeq
		}
		r.byTag[tagHex][rec.HomeNodeEPMCID] = rec
		existingNodeKeys[tagHex+"|"+rec.HomeNodeEPMCID] = struct{}{}
	}
	return len(verified), nil
}

// LookupTag returns all non-expired lease-authenticated home/fallback entries
// for tag, ordered with the lease's primary HomeNodeEPMCID first followed by
// its declared FallbackNodeEPMCIDs in preference order.
func (r *BackboneRouter) LookupTag(tag []byte) []syncwire.QRPRoutingTagField {
	if r == nil || ValidateRoutingTag(tag) != nil {
		return nil
	}
	nowMs := uint64(r.nowFn().UnixMilli())
	tagHex := hex.EncodeToString(tag)

	r.mu.RLock()
	bucket := r.byTag[tagHex]
	recs := make([]*RoutingRecord, 0, len(bucket))
	for _, rec := range bucket {
		if rec != nil && rec.Lease != nil && rec.Lease.ExpiresAtMs > nowMs {
			recs = append(recs, rec)
		}
	}
	r.mu.RUnlock()

	sort.Slice(recs, func(i, j int) bool {
		pi := homeNodeRank(recs[i].Lease, recs[i].HomeNodeEPMCID)
		pj := homeNodeRank(recs[j].Lease, recs[j].HomeNodeEPMCID)
		if pi != pj {
			return pi < pj
		}
		return recs[i].HomeNodeEPMCID < recs[j].HomeNodeEPMCID
	})

	out := make([]syncwire.QRPRoutingTagField, 0, len(recs))
	for _, rec := range recs {
		out = append(out, syncwire.QRPRoutingTagField{
			Tag:            append([]byte(nil), rec.Tag...),
			LeaseBytes:     append([]byte(nil), rec.LeaseBytes...),
			HomeNodeEPMCID: rec.HomeNodeEPMCID,
			Multiaddrs:     append([]string(nil), rec.Multiaddrs...),
		})
	}
	return out
}

// BuildSignedLookupReply builds a signed binary $QRP reply for tag and nonce.
func (r *BackboneRouter) BuildSignedLookupReply(tag, nonce []byte) ([]byte, error) {
	matches := r.LookupTag(tag)
	now := r.nowFn()
	expiresAtMs := uint64(now.Add(r.replyTTL).UnixMilli())
	fields := syncwire.QRPFields{
		Kind:           syncwire.QRPKindPage,
		Status:         syncwire.QRPStatusOk,
		SchemaName:     routingOpLookup,
		ProducerPeerID: r.peerID.String(),
		RecordCount:    uint32(len(matches)),
		TotalCount:     uint64(len(matches)),
		AsOfMs:         now.UnixMilli(),
		RoutingTags:    matches,
		Nonce:          append([]byte(nil), nonce...),
		ExpiresAtMs:    expiresAtMs,
	}
	payload := CanonicalQRPRoutingPayload(
		fields.Kind,
		fields.Status,
		fields.ProducerPeerID,
		fields.SchemaName,
		fields.RoutingTags,
		fields.Nonce,
		fields.ExpiresAtMs,
		r.signer.Algorithm,
	)
	sig, sigAlg, err := r.signer.Sign(payload)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(sigAlg, r.signer.Algorithm) {
		payload = CanonicalQRPRoutingPayload(
			fields.Kind,
			fields.Status,
			fields.ProducerPeerID,
			fields.SchemaName,
			fields.RoutingTags,
			fields.Nonce,
			fields.ExpiresAtMs,
			sigAlg,
		)
		sig, sigAlg, err = r.signer.Sign(payload)
		if err != nil {
			return nil, err
		}
	}
	fields.SignatureAlgorithm = sigAlg
	fields.Signature = sig
	return syncwire.BuildQRP(fields), nil
}

func (r *BackboneRouter) handleStream(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(routingStreamDeadline))
	remotePeer := s.Conn().RemotePeer().String()

	frame, err := syncwire.ReadFrame(s, defaultMaxFrameBytes)
	if err != nil {
		_ = s.Reset()
		return
	}
	req, err := syncwire.ParseQRP(frame)
	if err != nil || int8(req.KIND()) != syncwire.QRPKindRequest {
		_, _ = s.Write(syncwire.ErrorFrame(syncwire.QRPStatusError, "invalid_qrp", "invalid $QRP routing request", 400, 0))
		return
	}

	op := strings.TrimSpace(string(req.SCHEMA_NAME()))
	tags := ExtractQRPRoutingTags(req)
	switch op {
	case routingOpPublish:
		accepted, pubErr := r.PublishShard(context.Background(), remotePeer, tags)
		if pubErr != nil {
			_, _ = s.Write(syncwire.ErrorFrame(syncwire.QRPStatusError, "routing_rejected", pubErr.Error(), 403, 0))
			return
		}
		reply := syncwire.BuildQRP(syncwire.QRPFields{
			Kind:           syncwire.QRPKindPage,
			Status:         syncwire.QRPStatusOk,
			SchemaName:     routingOpPublish,
			ProducerPeerID: r.peerID.String(),
			RecordCount:    uint32(accepted),
			TotalCount:     uint64(accepted),
			Nonce:          append([]byte(nil), req.NONCEBytes()...),
			AsOfMs:         r.nowFn().UnixMilli(),
		})
		_, _ = s.Write(reply)
	case routingOpLookup:
		if len(tags) != 1 || ValidateRoutingTag(tags[0].Tag) != nil {
			_, _ = s.Write(syncwire.ErrorFrame(syncwire.QRPStatusError, "invalid_tag", "lookup requires one valid binary routing tag", 400, 0))
			return
		}
		reply, err := r.BuildSignedLookupReply(tags[0].Tag, req.NONCEBytes())
		if err != nil {
			_, _ = s.Write(syncwire.ErrorFrame(syncwire.QRPStatusError, "sign_failed", err.Error(), 500, 0))
			return
		}
		_, _ = s.Write(reply)
	default:
		_, _ = s.Write(syncwire.ErrorFrame(syncwire.QRPStatusError, "unsupported_op", "unknown account-routing operation", 400, 0))
	}
}

// ClientPublishShard opens a short-lived stream to backbonePeer to publish
// lease-authenticated routing tags, closing the stream immediately afterward.
func ClientPublishShard(
	ctx context.Context,
	h host.Host,
	backbonePeer peer.ID,
	entries []syncwire.QRPRoutingTagField,
) (uint32, error) {
	streamCtx, cancel := context.WithTimeout(ctx, routingStreamDeadline)
	defer cancel()
	s, err := h.NewStream(streamCtx, backbonePeer, AccountRoutingProtocolID)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(routingStreamDeadline))

	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	req := syncwire.BuildQRP(syncwire.QRPFields{
		Kind:           syncwire.QRPKindRequest,
		SchemaName:     routingOpPublish,
		ProducerPeerID: h.ID().String(),
		RoutingTags:    entries,
		Nonce:          nonce[:],
	})
	if _, err := s.Write(req); err != nil {
		return 0, err
	}
	respFrame, err := syncwire.ReadFrame(s, defaultMaxFrameBytes)
	if err != nil {
		return 0, err
	}
	resp, err := syncwire.ParseQRP(respFrame)
	if err != nil {
		return 0, err
	}
	if int8(resp.KIND()) == syncwire.QRPKindError || int8(resp.STATUS()) != syncwire.QRPStatusOk {
		return 0, fmt.Errorf("backbone rejected shard (%s): %s", string(resp.ERROR_CODE()), string(resp.MESSAGE()))
	}
	return resp.RECORD_COUNT(), nil
}

// ClientLookupTag queries backbonePeer for the home/fallback nodes of tag,
// cryptographically verifies BOTH the backbone's $QRP signature (with echoed
// nonce & expiry) AND every returned UserSignedRoutingLease against userEPM,
// and closes the backbone stream immediately so the backbone exits the data path.
func ClientLookupTag(
	ctx context.Context,
	h host.Host,
	backbonePeer peer.ID,
	tag []byte,
	backboneEPMBytes []byte,
	userEPMBytes []byte,
) ([]syncwire.QRPRoutingTagField, error) {
	if err := ValidateRoutingTag(tag); err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithTimeout(ctx, routingStreamDeadline)
	defer cancel()
	s, err := h.NewStream(streamCtx, backbonePeer, AccountRoutingProtocolID)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(routingStreamDeadline))

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	req := syncwire.BuildQRP(syncwire.QRPFields{
		Kind:       syncwire.QRPKindRequest,
		SchemaName: routingOpLookup,
		RoutingTags: []syncwire.QRPRoutingTagField{
			{Tag: tag},
		},
		Nonce: nonce[:],
	})
	if _, err := s.Write(req); err != nil {
		return nil, err
	}
	respFrame, err := syncwire.ReadFrame(s, defaultMaxFrameBytes)
	if err != nil {
		return nil, err
	}
	resp, err := syncwire.ParseQRP(respFrame)
	if err != nil {
		return nil, err
	}
	if int8(resp.KIND()) == syncwire.QRPKindError || int8(resp.STATUS()) != syncwire.QRPStatusOk {
		return nil, fmt.Errorf("backbone lookup failed (%s): %s", string(resp.ERROR_CODE()), string(resp.MESSAGE()))
	}
	now := time.Now().UTC()
	if err := VerifySignedQRP(resp, backboneEPMBytes, nonce[:], now); err != nil {
		return nil, err
	}
	tags := ExtractQRPRoutingTags(resp)
	for i, entry := range tags {
		lease, err := UnmarshalRoutingLease(entry.LeaseBytes)
		if err != nil {
			return nil, fmt.Errorf("reply entry %d invalid lease: %w", i, err)
		}
		if err := lease.VerifyAgainstUserEPM(userEPMBytes, now); err != nil {
			return nil, fmt.Errorf("reply entry %d lease verification failed: %w", i, err)
		}
		if !leaseAuthorizesHomeNode(lease, entry.HomeNodeEPMCID) {
			return nil, fmt.Errorf("reply entry %d unauthorized home node %s", i, entry.HomeNodeEPMCID)
		}
	}
	return tags, nil
}

func leaseAuthorizesHomeNode(lease *UserSignedRoutingLease, homeCID string) bool {
	if lease == nil {
		return false
	}
	homeCID = strings.TrimSpace(homeCID)
	if homeCID == "" {
		return false
	}
	if homeCID == strings.TrimSpace(lease.HomeNodeEPMCID) {
		return true
	}
	for _, fb := range lease.FallbackNodeEPMCIDs {
		if homeCID == strings.TrimSpace(fb) {
			return true
		}
	}
	return false
}

func homeNodeRank(lease *UserSignedRoutingLease, homeCID string) int {
	if lease == nil {
		return 1000
	}
	homeCID = strings.TrimSpace(homeCID)
	if homeCID == strings.TrimSpace(lease.HomeNodeEPMCID) {
		return 0
	}
	for i, fb := range lease.FallbackNodeEPMCIDs {
		if homeCID == strings.TrimSpace(fb) {
			return i + 1
		}
	}
	return 1000
}
