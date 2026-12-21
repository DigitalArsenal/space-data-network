package api

// OPEN PUBLISHING AND IPFS PUBLISHING — two operator switches on the existing
// publish route (POST /api/v1/data/publish/{schema}), no new route.
//
//   publishing.open_schemas   A standard listed here may be published, and its
//                             records read by CID, by anyone, without an
//                             account on this node: a record that carries its
//                             own author signature (a shared scenario) needs a
//                             node to hold it, not a node account to vouch for
//                             it. The lane is bounded node wide: one record
//                             size cap, one publish rate and one storage quota
//                             for every open publisher together. A request with
//                             a node session publishes as that session.
//   publishing.ipfs_schemas   A record of a standard listed here is also put in
//                             this node's blockstore as a pinned CIDv1 raw block
//                             (the record CID and the block CID are the same
//                             string) and announced to the routing system, so
//                             any IPFS peer or gateway fetches it by CID.
//
// Both lists are empty by default: a node opens nothing it was not told to.
// The blockstore half fails OPEN, like the account EPM lane: the record is
// stored either way, and the response says what IPFS holds.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	// OpenPublisher is the publisher identity of every record published
	// without a node session: quotas and provenance count them as one.
	OpenPublisher = "open-publish"

	// OpenPublishSignedScheme is the Authorization scheme for self-signed open
	// publishes (Authorization: SDN-Signed-Self pubkey="<hex>",
	// algorithm="<ml-dsa-65|ml-dsa-87|ed25519>", signature="<hex>").
	OpenPublishSignedScheme      = "SDN-Signed-Self"
	OpenPublishCanonicalVersion  = "SDN-OPEN-PUBLISH/v1"
	publishPath                  = "/api/v1/data/publish/"
	recordsPath                  = "/api/v1/data/records/"
	defaultOpenMaxRecordBytes    = 1 << 20 // Kubo's block limit: a bigger record could not be exchanged as one block
	defaultOpenPublishesPerMin   = 30
	defaultOpenPublishesPerKey   = 15
	maxTrackedOpenKeyLimiters    = 4096
	openKeyLimiterIdleExpiration = 15 * time.Minute
	recordBlockTimeout           = 30 * time.Second
)

// RecordBlockstore is the node's IPFS blockstore, as the publish route needs
// it: a record's bytes in, the block's CID out (pinned when the node pin
// policy pins shares of that standard); a held block announced once.
type RecordBlockstore interface {
	PutRecordBlock(ctx context.Context, schema string, data []byte) (cid string, pinned bool, err error)
	ProvideOnce(ctx context.Context, cid string) error
}

// RecordBlockFetcher retrieves raw CIDv1 record blocks from the node's IPFS
// blockstore (or Bitswap peers) when a record is not present in local storage.
type RecordBlockFetcher interface {
	GetRecordBlock(ctx context.Context, cid string, maxBytes int64) ([]byte, error)
}

type openKeyBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// openLane is the node-wide budget every sessionless open publish shares, plus
// per-signing-key rate buckets for self-signed open publishes (#3320).
type openLane struct {
	once       sync.Once
	limiter    *rate.Limiter
	keyMu      sync.Mutex
	keyBuckets map[string]*openKeyBucket
}

// IPFSPublication is what a publish response says about the record in IPFS.
type IPFSPublication struct {
	CID      string `json:"cid"`
	Pinned   bool   `json:"pinned"`
	Provided bool   `json:"provided"`
	Error    string `json:"error,omitempty"`
}

// SetRecordBlockstore attaches the node's blockstore; nil (the default)
// publishes to the record store only.
func (h *PublishHandler) SetRecordBlockstore(blockstore RecordBlockstore) {
	h.blockstore = blockstore
}

// OpenSchemaPublicPaths are the access-gate rules the open schemas need (the
// publish route, and the record read by CID): on a locked node a path without
// one needs an admin before any handler runs.
func OpenSchemaPublicPaths(cfg *config.PublishingConfig) []string {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	paths := make([]string, 0, 2*len(cfg.OpenSchemas))
	for _, schema := range cfg.OpenSchemas {
		if schema = strings.TrimSpace(schema); schema != "" {
			paths = append(paths, "POST "+publishPath+schema, recordsPath+schema+"/")
		}
	}
	return paths
}

func listed(list []string, schema string) bool {
	for _, entry := range list {
		if strings.EqualFold(strings.TrimSpace(entry), schema) {
			return true
		}
	}
	return false
}

func (h *PublishHandler) isOpenSchema(schema string) bool {
	return schema != "" && listed(h.cfg.OpenSchemas, schema) && h.isSchemaAllowed(schema)
}

func (h *PublishHandler) isSignatureRequiredSchema(schema string) bool {
	return schema != "" && listed(h.cfg.RequireValidSignatureSchemas, schema)
}

func (h *PublishHandler) isIPFSSchema(schema string) bool {
	return listed(h.cfg.IPFSSchemas, schema)
}

func isSchemaAllowedInPublishing(cfg *config.PublishingConfig, schema string) bool {
	if cfg == nil || len(cfg.AllowedSchemas) == 0 {
		return true
	}
	for _, allowed := range cfg.AllowedSchemas {
		if strings.EqualFold(strings.TrimSpace(allowed), schema) {
			return true
		}
	}
	return false
}

func openMaxRecordBytesFor(cfg *config.PublishingConfig) int64 {
	if cfg != nil && cfg.OpenMaxRecordBytes > 0 {
		return int64(cfg.OpenMaxRecordBytes)
	}
	return defaultOpenMaxRecordBytes
}

func (h *PublishHandler) openMaxRecordBytes() int64 {
	return openMaxRecordBytesFor(h.cfg)
}

func (h *PublishHandler) openLimiterFor() *rate.Limiter {
	h.open.once.Do(func() {
		perMinute := h.cfg.OpenPublishesPerMinute
		if perMinute <= 0 {
			perMinute = defaultOpenPublishesPerMin
		}
		h.open.limiter = rate.NewLimiter(rate.Limit(float64(perMinute)/60), perMinute)
	})
	return h.open.limiter
}

func (h *PublishHandler) openKeyLimiterFor(keyID string) *rate.Limiter {
	perMinute := h.cfg.OpenPublishesPerMinutePerKey
	if perMinute <= 0 {
		perMinute = defaultOpenPublishesPerKey
	}
	now := time.Now()
	h.open.keyMu.Lock()
	defer h.open.keyMu.Unlock()
	if h.open.keyBuckets == nil {
		h.open.keyBuckets = make(map[string]*openKeyBucket)
	}
	if b, ok := h.open.keyBuckets[keyID]; ok {
		b.lastSeen = now
		return b.limiter
	}
	if len(h.open.keyBuckets) >= maxTrackedOpenKeyLimiters {
		cutoff := now.Add(-openKeyLimiterIdleExpiration)
		for k, v := range h.open.keyBuckets {
			if v.lastSeen.Before(cutoff) {
				delete(h.open.keyBuckets, k)
			}
		}
		// If still full under sustained key flood, drop one oldest entry.
		if len(h.open.keyBuckets) >= maxTrackedOpenKeyLimiters {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range h.open.keyBuckets {
				if oldestKey == "" || v.lastSeen.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.lastSeen
				}
			}
			if oldestKey != "" {
				delete(h.open.keyBuckets, oldestKey)
			}
		}
	}
	limiter := rate.NewLimiter(rate.Limit(float64(perMinute)/60), perMinute)
	h.open.keyBuckets[keyID] = &openKeyBucket{limiter: limiter, lastSeen: now}
	return limiter
}

// OpenPublishCanonicalMessage returns the exact byte payload signed by
// Authorization: SDN-Signed-Self for open-lane publishes (#3320).
func OpenPublishCanonicalMessage(method, requestURI string, body []byte) []byte {
	bodySum := sha256.Sum256(body)
	canonical := strings.Join([]string{
		OpenPublishCanonicalVersion,
		strings.ToUpper(strings.TrimSpace(method)),
		requestURI,
		hex.EncodeToString(bodySum[:]),
	}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	return digest[:]
}

var errNoOpenSelfSignature = errors.New("no self-signed open publish authorization")

func verifyOpenSelfSignedRequest(r *http.Request, maxBytes int64) (keyID string, err error) {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if raw == "" {
		return "", errNoOpenSelfSignature
	}
	scheme, params, found := strings.Cut(raw, " ")
	if !found || !strings.EqualFold(strings.TrimSpace(scheme), OpenPublishSignedScheme) {
		return "", errNoOpenSelfSignature
	}

	var pubHex, alg, sigHex string
	for _, part := range strings.Split(params, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "pubkey":
			pubHex = strings.TrimPrefix(v, "0x")
		case "algorithm", "alg":
			alg = strings.ToLower(strings.TrimSpace(v))
		case "signature", "sig":
			sigHex = strings.TrimPrefix(v, "0x")
		}
	}
	if pubHex == "" || sigHex == "" {
		return "", fmt.Errorf("malformed %s authorization", OpenPublishSignedScheme)
	}
	pub, err := hex.DecodeString(pubHex)
	if err != nil {
		return "", fmt.Errorf("invalid %s pubkey hex", OpenPublishSignedScheme)
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return "", fmt.Errorf("invalid %s signature hex", OpenPublishSignedScheme)
	}

	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		body, err = io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
		if err != nil {
			return "", fmt.Errorf("read signed body: %w", err)
		}
		if int64(len(body)) > maxBytes {
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
			return "", fmt.Errorf("request body exceeds %d bytes", maxBytes)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	msg := OpenPublishCanonicalMessage(r.Method, r.URL.RequestURI(), body)
	switch alg {
	case "", "ml-dsa-65", "mldsa65", "ml-dsa-87", "mldsa87":
		if _, verifyErr := pqcrypto.MLDSAVerify(pub, msg, sig); verifyErr != nil {
			return "", fmt.Errorf("invalid ML-DSA signature: %w", verifyErr)
		}
	case "ed25519":
		if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, msg, sig) {
			return "", errors.New("invalid Ed25519 signature")
		}
	default:
		return "", fmt.Errorf("unsupported %s algorithm %q", OpenPublishSignedScheme, alg)
	}

	fp := sha256.Sum256(pub)
	return "open-key:" + hex.EncodeToString(fp[:16]), nil
}

// openOr serves an open schema's single-record publish with or without a node
// session, and everything else through protect.
func (h *PublishHandler) openOr(protect func(http.HandlerFunc) http.HandlerFunc, next http.HandlerFunc) http.HandlerFunc {
	protected := protect(next)
	open := h.authHandler.OptionalAuth(func(w http.ResponseWriter, r *http.Request) {
		if auth.SessionFromContext(r.Context()) == nil {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			schema := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, publishPath), "/")
			maxBytes := h.openMaxRecordBytes()
			publisherID := OpenPublisher

			keyID, sigErr := verifyOpenSelfSignedRequest(r, maxBytes)
			switch {
			case sigErr == nil:
				publisherID = keyID
				if !h.openKeyLimiterFor(keyID).Allow() {
					w.Header().Set("Retry-After", "60")
					writeError(w, http.StatusTooManyRequests, "signing key rate limit exceeded on open publish lane; try again in a minute")
					return
				}
			case errors.Is(sigErr, errNoOpenSelfSignature):
				if h.isSignatureRequiredSchema(schema) {
					writeError(w, http.StatusUnauthorized, "valid cryptographic signature required for open publishing of "+schema)
					return
				}
			default:
				writeError(w, http.StatusUnauthorized, "open publish signature verification failed: "+sigErr.Error())
				return
			}

			if !h.openLimiterFor().Allow() {
				w.Header().Set("Retry-After", "60")
				writeError(w, http.StatusTooManyRequests, "open publishing is busy on this node; try again in a minute")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			session := &auth.Session{XPub: publisherID, TrustLevel: peers.Untrusted}
			r = r.WithContext(auth.ContextWithSession(r.Context(), session))
		}
		next(w, r)
	})
	return func(w http.ResponseWriter, r *http.Request) {
		schema := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, publishPath), "/")
		if h.isOpenSchema(schema) {
			open(w, r)
			return
		}
		protected(w, r)
	}
}

// publishToIPFS stores the record's bytes as a raw block and announces it, when its standard is an IPFS schema and a blockstore is attached. nil
// means the record is not published to IPFS on this node.
func (h *PublishHandler) publishToIPFS(ctx context.Context, schema, cid string, data []byte) *IPFSPublication {
	if h.blockstore == nil || !h.isIPFSSchema(schema) {
		return nil
	}
	out := &IPFSPublication{CID: cid}
	ctx, cancel := context.WithTimeout(ctx, recordBlockTimeout)
	defer cancel()
	blockCID, pinned, err := h.blockstore.PutRecordBlock(ctx, schema, data)
	if err != nil {
		out.Error = "store: " + err.Error()
		log.Warnf("Could not store %s record %s in the blockstore: %v", schema, cid, err)
		return out
	}
	if strings.TrimSpace(blockCID) != cid {
		out.Error = "the blockstore holds the record as " + blockCID
		log.Warnf("%s record %s stored in the blockstore under a different CID (%s)", schema, cid, blockCID)
		return out
	}
	out.Pinned = pinned
	if err := h.blockstore.ProvideOnce(ctx, cid); err != nil {
		out.Error = "provide: " + err.Error()
		log.Warnf("Could not announce %s record %s: %v", schema, cid, err)
		return out
	}
	out.Provided = true
	return out
}
