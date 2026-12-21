package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

const (
	// BackendKubo / R2 / S3 / CDNGateway / GoogleDrive / PeerNode align 1:1 with
	// SDS v1.363.0 DPM.dpmStorageBackend enum names (#3356, #3358).
	BackendKubo        = "KUBO"
	BackendR2          = "R2"
	BackendS3          = "S3"
	BackendCDNGateway  = "CDN_GATEWAY"
	BackendGoogleDrive = "GOOGLE_DRIVE"
	BackendPeerNode    = "PEER_NODE"

	// AccessPolicy values align 1:1 with SDS v1.363.0 DPM.dpmAccessPolicy.
	AccessPrivateE2EE   = "PRIVATE_E2EE"
	AccessOrgCluster    = "ORG_CLUSTER"
	AccessACLGranted    = "ACL_GRANTED"
	AccessPublicGateway = "PUBLIC_GATEWAY"

	// GoogleDriveFileScope is the ONLY permitted OAuth scope for Google Drive
	// uploads — strictly non-restricted so operators avoid annual CASA Tier 2
	// security audit traps (#3358).
	GoogleDriveFileScope = "https://www.googleapis.com/auth/drive.file"

	// GoogleDriveDailyUploadCapBytes enforces Google Drive's hard 750 GiB/day cap.
	GoogleDriveDailyUploadCapBytes int64 = 750 * 1024 * 1024 * 1024
)

var (
	ErrBackendNotConfigured     = errors.New("storage: requested backend is not configured on this node")
	ErrAccessPolicyDenied       = errors.New("storage: requested access policy is not permitted on this backend")
	ErrCIDIntegrityMismatch     = errors.New("storage: retrieved bytes failed CIDv1 integrity check")
	ErrGoogleDriveScopeRefused  = errors.New("storage: restricted Google Drive OAuth scope refused; use drive.file only")
	ErrGoogleDriveQuotaExceeded = errors.New("storage: Google Drive 750 GiB/day upload quota exceeded")
	ErrRangeNotSatisfiable      = errors.New("storage: HTTP byte range not satisfiable")
)

// ComputeObjectCIDv1 returns the deterministic raw CIDv1 (sha2-256) used to
// prove content integrity across all pluggable storage backends.
func ComputeObjectCIDv1(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("storage: empty object")
	}
	sum := sha256.Sum256(data)
	m, err := mh.Encode(sum[:], mh.SHA2_256)
	if err != nil {
		return "", err
	}
	return cid.NewCidV1(cid.Raw, m).String(), nil
}

// VerifyObjectCID proves data hashes to expectedCID.
func VerifyObjectCID(expectedCID string, data []byte) error {
	actual, err := ComputeObjectCIDv1(data)
	if err != nil {
		return err
	}
	if strings.TrimSpace(expectedCID) != actual {
		return fmt.Errorf("%w: got %s want %s", ErrCIDIntegrityMismatch, actual, expectedCID)
	}
	return nil
}

// ObjectBackend is a configurable node storage adapter (zero hardcoded paid
// flags: behavior emerges purely from operator-configured adapters + policies).
type ObjectBackend interface {
	BackendKind() string
	Put(ctx context.Context, cidStr string, data []byte) error
	Get(ctx context.Context, cidStr string) ([]byte, error)
	GetRange(ctx context.Context, cidStr string, start, end int64) (slice []byte, totalSize int64, err error)
}

// LocalKuboObjectBackend stores raw CIDv1 blocks in-process (backed by local
// Kubo / memory blockstore) with exact byte-range reads.
type LocalKuboObjectBackend struct {
	mu     sync.RWMutex
	blocks map[string][]byte
}

func NewLocalKuboObjectBackend() *LocalKuboObjectBackend {
	return &LocalKuboObjectBackend{blocks: make(map[string][]byte)}
}

func (b *LocalKuboObjectBackend) BackendKind() string { return BackendKubo }

func (b *LocalKuboObjectBackend) Put(_ context.Context, cidStr string, data []byte) error {
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return err
	}
	b.mu.Lock()
	b.blocks[cidStr] = append([]byte(nil), data...)
	b.mu.Unlock()
	return nil
}

func (b *LocalKuboObjectBackend) Get(_ context.Context, cidStr string) ([]byte, error) {
	b.mu.RLock()
	data, ok := b.blocks[cidStr]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("storage: cid %s not found in kubo backend", cidStr)
	}
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return nil, err
	}
	return append([]byte(nil), data...), nil
}

func (b *LocalKuboObjectBackend) GetRange(_ context.Context, cidStr string, start, end int64) ([]byte, int64, error) {
	b.mu.RLock()
	data, ok := b.blocks[cidStr]
	b.mu.RUnlock()
	if !ok {
		return nil, 0, fmt.Errorf("storage: cid %s not found in kubo backend", cidStr)
	}
	return sliceByteRange(data, start, end)
}

// S3ObjectBackend speaks S3v4-signed HTTP PUT / GET / Range GET to Cloudflare
// R2 or any S3-compatible object store (#3358).
type S3ObjectBackend struct {
	Kind      string // BackendR2 or BackendS3
	Endpoint  string
	Bucket    string
	Prefix    string
	Region    string
	AccessKey string
	SecretKey string
	Client    *http.Client
}

func (b *S3ObjectBackend) BackendKind() string {
	if strings.TrimSpace(b.Kind) == BackendR2 {
		return BackendR2
	}
	return BackendS3
}

func (b *S3ObjectBackend) objectURL(cidStr string) string {
	base := strings.TrimRight(strings.TrimSpace(b.Endpoint), "/")
	prefix := strings.Trim(strings.TrimSpace(b.Prefix), "/")
	if prefix != "" {
		return fmt.Sprintf("%s/%s/%s/%s", base, strings.Trim(b.Bucket, "/"), prefix, url.PathEscape(cidStr))
	}
	return fmt.Sprintf("%s/%s/%s", base, strings.Trim(b.Bucket, "/"), url.PathEscape(cidStr))
}

func (b *S3ObjectBackend) httpClient() *http.Client {
	if b.Client != nil {
		return b.Client
	}
	return http.DefaultClient
}

func (b *S3ObjectBackend) signV4(req *http.Request, payloadHashHex string, now time.Time) {
	if strings.TrimSpace(b.AccessKey) == "" || strings.TrimSpace(b.SecretKey) == "" {
		return
	}
	region := strings.TrimSpace(b.Region)
	if region == "" {
		region = "auto"
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHashHex)

	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", req.URL.Host, payloadHashHex, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalReq := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHashHex,
	}, "\n")
	crHash := sha256.Sum256([]byte(canonicalReq))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(crHash[:]),
	}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+b.SecretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	sig := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", b.AccessKey, scope, signedHeaders, sig))
}

func hmacSHA256(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(msg)
	return m.Sum(nil)
}

func (b *S3ObjectBackend) Put(ctx context.Context, cidStr string, data []byte) error {
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.objectURL(cidStr), bytes.NewReader(data))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	b.signV4(req, hex.EncodeToString(sum[:]), time.Now().UTC())
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("storage %s PUT failed: HTTP %d", b.BackendKind(), resp.StatusCode)
	}
	return nil
}

func (b *S3ObjectBackend) Get(ctx context.Context, cidStr string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.objectURL(cidStr), nil)
	if err != nil {
		return nil, err
	}
	emptyHash := sha256.Sum256(nil)
	b.signV4(req, hex.EncodeToString(emptyHash[:]), time.Now().UTC())
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage %s GET failed: HTTP %d", b.BackendKind(), resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (b *S3ObjectBackend) GetRange(ctx context.Context, cidStr string, start, end int64) ([]byte, int64, error) {
	if start < 0 || (end >= 0 && end < start) {
		return nil, 0, ErrRangeNotSatisfiable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.objectURL(cidStr), nil)
	if err != nil {
		return nil, 0, err
	}
	if end >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	} else {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	emptyHash := sha256.Sum256(nil)
	b.signV4(req, hex.EncodeToString(emptyHash[:]), time.Now().UTC())
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return nil, 0, ErrRangeNotSatisfiable
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("storage %s range GET failed: HTTP %d", b.BackendKind(), resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	totalSize := parseContentRangeTotal(resp.Header.Get("Content-Range"), int64(len(body)))
	if resp.StatusCode == http.StatusOK {
		return sliceByteRange(body, start, end)
	}
	return body, totalSize, nil
}

// CDNGatewayBackend serves and fetches CID-verified payloads over HTTP/HTTP3
// with standards-compliant `HTTP 206 Partial Content` range responses (#1706, #3358).
type CDNGatewayBackend struct {
	BaseURL string
	Origin  ObjectBackend
	Client  *http.Client
}

func (b *CDNGatewayBackend) BackendKind() string { return BackendCDNGateway }

func (b *CDNGatewayBackend) Put(ctx context.Context, cidStr string, data []byte) error {
	if b.Origin == nil {
		return errors.New("storage: CDN gateway has no origin backend")
	}
	return b.Origin.Put(ctx, cidStr, data)
}

func (b *CDNGatewayBackend) Get(ctx context.Context, cidStr string) ([]byte, error) {
	if strings.TrimSpace(b.BaseURL) != "" {
		c := b.Client
		if c == nil {
			c = http.DefaultClient
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(b.BaseURL, "/")+"/ipfs/"+url.PathEscape(cidStr), nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("storage CDN GET failed: HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if err := VerifyObjectCID(cidStr, data); err != nil {
			return nil, err
		}
		return data, nil
	}
	if b.Origin == nil {
		return nil, ErrBackendNotConfigured
	}
	return b.Origin.Get(ctx, cidStr)
}

func (b *CDNGatewayBackend) GetRange(ctx context.Context, cidStr string, start, end int64) ([]byte, int64, error) {
	if strings.TrimSpace(b.BaseURL) != "" {
		c := b.Client
		if c == nil {
			c = http.DefaultClient
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(b.BaseURL, "/")+"/ipfs/"+url.PathEscape(cidStr), nil)
		if err != nil {
			return nil, 0, err
		}
		if end >= 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			return nil, 0, ErrRangeNotSatisfiable
		}
		if resp.StatusCode != http.StatusPartialContent {
			return nil, 0, fmt.Errorf("storage CDN range GET expected 206 Partial Content, got HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, 0, err
		}
		return body, parseContentRangeTotal(resp.Header.Get("Content-Range"), int64(len(body))), nil
	}
	if b.Origin == nil {
		return nil, 0, ErrBackendNotConfigured
	}
	return b.Origin.GetRange(ctx, cidStr, start, end)
}

// ServeGatewayRangeHTTP serves `/ipfs/<cid>` with true HTTP `206 Partial Content`
// (`Accept-Ranges: bytes`, `Content-Range`, `ETag: "<cid>"`, `416` on invalid range).
func ServeGatewayRangeHTTP(origin ObjectBackend) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cidStr := strings.TrimPrefix(r.URL.Path, "/ipfs/")
		cidStr = strings.Trim(cidStr, "/")
		if cidStr == "" || origin == nil {
			http.Error(w, "cid required", http.StatusBadRequest)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"`+cidStr+`"`)
		rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
		if rangeHdr == "" {
			data, err := origin.Get(r.Context(), cidStr)
			if err != nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		start, end, ok := parseSingleByteRange(rangeHdr)
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice, total, err := origin.GetRange(r.Context(), cidStr, start, end)
		if errors.Is(err, ErrRangeNotSatisfiable) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		actualEnd := start + int64(len(slice)) - 1
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, actualEnd, total))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	})
}

// GoogleDriveFileBackend is a Google Drive storage adapter strictly locked to
// the non-restricted `https://www.googleapis.com/auth/drive.file` OAuth scope
// (avoiding CASA Tier 2 annual audits) and Google Drive's 750 GiB/day cap (#3358).
type GoogleDriveFileBackend struct {
	mu               sync.Mutex
	oauthScope       string
	dailyUploaded    int64
	dailyCapBytes    int64
	dayBucket        string
	backing          ObjectBackend // local test stub or Drive HTTP transport
}

func NewGoogleDriveFileBackend(oauthScope string, dailyCapBytes int64, backing ObjectBackend) (*GoogleDriveFileBackend, error) {
	if strings.TrimSpace(oauthScope) != GoogleDriveFileScope {
		return nil, fmt.Errorf("%w: got %q", ErrGoogleDriveScopeRefused, oauthScope)
	}
	if dailyCapBytes <= 0 {
		dailyCapBytes = GoogleDriveDailyUploadCapBytes
	}
	if backing == nil {
		backing = NewLocalKuboObjectBackend()
	}
	return &GoogleDriveFileBackend{
		oauthScope:    GoogleDriveFileScope,
		dailyCapBytes: dailyCapBytes,
		dayBucket:     time.Now().UTC().Format("2006-01-02"),
		backing:       backing,
	}, nil
}

func (b *GoogleDriveFileBackend) BackendKind() string { return BackendGoogleDrive }

func (b *GoogleDriveFileBackend) Put(ctx context.Context, cidStr string, data []byte) error {
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return err
	}
	b.mu.Lock()
	today := time.Now().UTC().Format("2006-01-02")
	if b.dayBucket != today {
		b.dayBucket = today
		b.dailyUploaded = 0
	}
	if b.dailyUploaded+int64(len(data)) > b.dailyCapBytes {
		b.mu.Unlock()
		return ErrGoogleDriveQuotaExceeded
	}
	b.dailyUploaded += int64(len(data))
	b.mu.Unlock()
	return b.backing.Put(ctx, cidStr, data)
}

func (b *GoogleDriveFileBackend) Get(ctx context.Context, cidStr string) ([]byte, error) {
	return b.backing.Get(ctx, cidStr)
}

func (b *GoogleDriveFileBackend) GetRange(ctx context.Context, cidStr string, start, end int64) ([]byte, int64, error) {
	return b.backing.GetRange(ctx, cidStr, start, end)
}

// PeerNodeObjectBackend delegates CID storage/retrieval to a remote peer SDN
// full node.
type PeerNodeObjectBackend struct {
	PeerID  string
	Backing ObjectBackend
}

func (b *PeerNodeObjectBackend) BackendKind() string { return BackendPeerNode }
func (b *PeerNodeObjectBackend) Put(ctx context.Context, cidStr string, data []byte) error {
	return b.Backing.Put(ctx, cidStr, data)
}
func (b *PeerNodeObjectBackend) Get(ctx context.Context, cidStr string) ([]byte, error) {
	return b.Backing.Get(ctx, cidStr)
}
func (b *PeerNodeObjectBackend) GetRange(ctx context.Context, cidStr string, start, end int64) ([]byte, int64, error) {
	return b.Backing.GetRange(ctx, cidStr, start, end)
}

// UploadReceipt describes one CID-verified upload onto a user-selected backend
// and access policy, accompanied by its canonical SDS $DPM FlatBuffer.
type UploadReceipt struct {
	CID          string
	Backend      string
	AccessPolicy string
	ByteSize     int64
	DPMBytes     []byte
}

// PluggableStorageRouter dispatches user uploads and CID-verified reads across
// declaratively configured node storage adapters (zero hardcoded paid tiers).
type PluggableStorageRouter struct {
	mu              sync.RWMutex
	backends        map[string]ObjectBackend
	allowedPolicies map[string]map[string]bool
	revSeq          uint64
}

func NewPluggableStorageRouter() *PluggableStorageRouter {
	return &PluggableStorageRouter{
		backends:        make(map[string]ObjectBackend),
		allowedPolicies: make(map[string]map[string]bool),
	}
}

// RegisterBackend enables an adapter on this node with its permitted access policies.
func (r *PluggableStorageRouter) RegisterBackend(backend ObjectBackend, policies ...string) {
	if r == nil || backend == nil {
		return
	}
	kind := backend.BackendKind()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.backends[kind] = backend
	pset := make(map[string]bool, len(policies))
	if len(policies) == 0 {
		pset[AccessPrivateE2EE] = true
		pset[AccessOrgCluster] = true
		pset[AccessACLGranted] = true
		pset[AccessPublicGateway] = true
	} else {
		for _, p := range policies {
			pset[strings.ToUpper(strings.TrimSpace(p))] = true
		}
	}
	r.allowedPolicies[kind] = pset
}

// Upload stores payload on the user-selected backend under accessPolicy, proves
// CIDv1 integrity, and emits a canonical size-prefixed SDS $DPM FlatBuffer.
func (r *PluggableStorageRouter) Upload(
	ctx context.Context,
	backendKind string,
	accessPolicy string,
	providerEPMCID string,
	data []byte,
) (*UploadReceipt, error) {
	kind := strings.ToUpper(strings.TrimSpace(backendKind))
	policy := strings.ToUpper(strings.TrimSpace(accessPolicy))
	r.mu.RLock()
	backend, ok := r.backends[kind]
	pset := r.allowedPolicies[kind]
	r.mu.RUnlock()
	if !ok || backend == nil {
		return nil, fmt.Errorf("%w: %s", ErrBackendNotConfigured, kind)
	}
	if !pset[policy] {
		return nil, fmt.Errorf("%w: %s on %s", ErrAccessPolicyDenied, policy, kind)
	}
	cidStr, err := ComputeObjectCIDv1(data)
	if err != nil {
		return nil, err
	}
	if err := backend.Put(ctx, cidStr, data); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.revSeq++
	rev := r.revSeq
	r.mu.Unlock()

	dpmBytes := buildStorageDPM(cidStr, providerEPMCID, kind, policy, rev)
	return &UploadReceipt{
		CID:          cidStr,
		Backend:      kind,
		AccessPolicy: policy,
		ByteSize:     int64(len(data)),
		DPMBytes:     dpmBytes,
	}, nil
}

// Fetch retrieves cidStr from backendKind and proves CIDv1 integrity.
func (r *PluggableStorageRouter) Fetch(ctx context.Context, backendKind, cidStr string) ([]byte, error) {
	kind := strings.ToUpper(strings.TrimSpace(backendKind))
	r.mu.RLock()
	backend, ok := r.backends[kind]
	r.mu.RUnlock()
	if !ok || backend == nil {
		return nil, fmt.Errorf("%w: %s", ErrBackendNotConfigured, kind)
	}
	data, err := backend.Get(ctx, cidStr)
	if err != nil {
		return nil, err
	}
	if err := VerifyObjectCID(cidStr, data); err != nil {
		return nil, err
	}
	return data, nil
}

// FetchRange retrieves an inclusive byte range [start, end] from backendKind.
func (r *PluggableStorageRouter) FetchRange(ctx context.Context, backendKind, cidStr string, start, end int64) ([]byte, int64, error) {
	kind := strings.ToUpper(strings.TrimSpace(backendKind))
	r.mu.RLock()
	backend, ok := r.backends[kind]
	r.mu.RUnlock()
	if !ok || backend == nil {
		return nil, 0, fmt.Errorf("%w: %s", ErrBackendNotConfigured, kind)
	}
	return backend.GetRange(ctx, cidStr, start, end)
}

func buildStorageDPM(cidStr, providerEPMCID, backendKind, accessPolicy string, revSeq uint64) []byte {
	b := flatbuffers.NewBuilder(256)
	idOff := b.CreateString(cidStr)
	var provOff flatbuffers.UOffsetT
	if strings.TrimSpace(providerEPMCID) != "" {
		provOff = b.CreateString(strings.TrimSpace(providerEPMCID))
	}
	DPM.DPMStart(b)
	DPM.DPMAddDATASET_ID(b, idOff)
	DPM.DPMAddUPDATE_ID(b, idOff)
	if provOff != 0 {
		DPM.DPMAddPROVIDER_EPM_CID(b, provOff)
	}
	DPM.DPMAddSTORAGE_BACKEND(b, DPM.EnumValuesdpmStorageBackend[backendKind])
	DPM.DPMAddACCESS_POLICY(b, DPM.EnumValuesdpmAccessPolicy[accessPolicy])
	DPM.DPMAddREVISION_SEQ(b, revSeq)
	DPM.FinishSizePrefixedDPMBuffer(b, DPM.DPMEnd(b))
	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out
}

func sliceByteRange(data []byte, start, end int64) ([]byte, int64, error) {
	total := int64(len(data))
	if start < 0 || start >= total {
		return nil, total, ErrRangeNotSatisfiable
	}
	if end < 0 || end >= total {
		end = total - 1
	}
	if end < start {
		return nil, total, ErrRangeNotSatisfiable
	}
	out := make([]byte, end-start+1)
	copy(out, data[start:end+1])
	return out, total, nil
}

func parseSingleByteRange(hdr string) (start, end int64, ok bool) {
	if !strings.HasPrefix(strings.ToLower(hdr), "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(hdr[len("bytes="):])
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	if strings.TrimSpace(parts[1]) == "" {
		return s, -1, true
	}
	e, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	return s, e, true
}

func parseContentRangeTotal(hdr string, fallback int64) int64 {
	idx := strings.LastIndex(hdr, "/")
	if idx < 0 {
		return fallback
	}
	v, err := strconv.ParseInt(strings.TrimSpace(hdr[idx+1:]), 10, 64)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}
