package license

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// zeroBytes overwrites a byte slice with zeros to clear sensitive key material.
func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

const (
	defaultPluginCatalogFile   = "catalog.json"
	defaultPluginRootDirName   = "plugins"
	defaultPluginContentType   = "application/wasm"
	defaultPluginCacheControl  = "public, max-age=300, s-maxage=3600, stale-while-revalidate=86400"
	defaultPluginRequiredScope = "orbpro:base"
	defaultMaxGrantTimeoutMs   = int64(300_000)
	pluginRuntimeStatusStopped = "stopped"
	pluginRuntimeStatusRunning = "running"
	pluginRuntimeStatusError   = "error"

	// ProtectedDeliveryScheme names the one encrypted-artifact envelope the node
	// opens: space-data-module-sdk PROTECTED_DELIVERY_SCHEME (encryptBytesForRecipient),
	// X25519+ML-KEM-768 -> HKDF-SHA256 -> AES-256-GCM with the $ENC record in a $REC trailer.
	ProtectedDeliveryScheme = "x25519-mlkem768-hkdf-aes-256-gcm-rec"
)

// protectedDeliveryEnvelope is the JSON envelope space-data-module-sdk
// encryptBytesForRecipient produces (createEncryptedEnvelopePayload): the
// protected blob (ciphertext || $REC collection || trailer) in base64.
type protectedDeliveryEnvelope struct {
	Scheme              string `json:"scheme"`
	ProtectedBlobBase64 string `json:"protectedBlobBase64"`
}

var pluginIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// PluginCatalogFile is the on-disk plugin catalog format.
type PluginCatalogFile struct {
	Plugins []PluginCatalogEntry `json:"plugins"`
}

// PluginDependencyRef is a declared dependency on another plugin. It mirrors the
// PLG.PluginDependency wire table and is the unit the dependency resolver walks
// when it recursively pulls a module's transitive closure through the grant flow.
type PluginDependencyRef struct {
	PluginID   string `json:"plugin_id"`
	MinVersion string `json:"min_version,omitempty"`
	MaxVersion string `json:"max_version,omitempty"`
}

// PluginRetainedVersionEntry persists a previously published encrypted version
// of a module alongside the current catalog entry when the module's
// grant-policy.json rule enables retain_previous_versions (stack #2678).
type PluginRetainedVersionEntry struct {
	Version         string `json:"version"`
	EncryptedPath   string `json:"encrypted_path"`
	KeyPath         string `json:"key_path"`
	SignatureHex    string `json:"signature_hex,omitempty"`
	SignerPubKeyHex string `json:"signer_pubkey_hex,omitempty"`
	UploadedAt      string `json:"uploaded_at,omitempty"`
}

// PluginCatalogEntry describes a plugin bundle and its key material location.
type PluginCatalogEntry struct {
	ID                string                `json:"id"`
	Version           string                `json:"version"`
	RequiredScope     string                `json:"required_scope"`
	EncryptedPath     string                `json:"encrypted_path,omitempty"`
	KeyPath           string                `json:"key_path,omitempty"`
	PlainPath         string                `json:"plain_path,omitempty"`
	ContentType       string                `json:"content_type,omitempty"`
	CacheControl      string                `json:"cache_control,omitempty"`
	AllowedXpubs      []string              `json:"allowed_xpubs,omitempty"`
	Dependencies      []PluginDependencyRef `json:"dependencies,omitempty"`
	MaxGrantTimeoutMs int64                 `json:"max_grant_timeout_ms,omitempty"`

	// GrantPolicy is the publisher's entitlement declaration for this module:
	// "allowlist" (default, fail-closed), "open", or "link-key". Unset falls
	// through to grant-policy.json. See grant_policy.go.
	GrantPolicy string `json:"grant_policy,omitempty"`

	// Upload audit fields (set when uploaded via API).
	SignatureHex    string `json:"signature_hex,omitempty"`
	SignerPubKeyHex string `json:"signer_pubkey_hex,omitempty"`
	UploadedAt      string `json:"uploaded_at,omitempty"`

	// RetainedVersions holds up to retain_previous_versions superseded encrypted
	// versions of this module, newest first, so older clients/previews stay
	// grantable across ships and restarts (stack #2678).
	RetainedVersions []PluginRetainedVersionEntry `json:"retained_versions,omitempty"`
}

// PluginDescriptor is safe to return publicly (no key path information).
type PluginDescriptor struct {
	ID              string `json:"id"`
	Version         string `json:"version"`
	PluginType      string `json:"plugin_type,omitempty"`
	RequiredScope   string `json:"required_scope"`
	ContentType     string `json:"content_type"`
	CacheControl    string `json:"cache_control"`
	BundleSHA256    string `json:"bundle_sha256"`
	SizeBytes       int64  `json:"size_bytes"`
	SignatureHex    string `json:"signature_hex,omitempty"`
	SignerPubKeyHex string `json:"signer_pubkey_hex,omitempty"`
	UploadedAt      string `json:"uploaded_at,omitempty"`
	Status          string `json:"status"`
	StatusMessage   string `json:"status_message,omitempty"`

	// GrantPolicy is the module's declared entitlement policy. Publishing it
	// is deliberate: a client is entitled to know whether a module is open
	// or allowlisted before it spends a challenge round trip on it.
	GrantPolicy string `json:"grant_policy,omitempty"`
}

// PluginAsset is an in-memory validated plugin metadata record.
type PluginAsset struct {
	ID                string
	Version           string
	RequiredScope     string
	ContentType       string
	CacheControl      string
	BundleSHA256      string
	SizeBytes         int64
	AllowedXpubs      []string
	Dependencies      []PluginDependencyRef
	MaxGrantTimeoutMs int64
	GrantPolicy       string
	SignatureHex      string
	SignerPubKeyHex   string
	UploadedAt        string

	// PluginType is the module's declared `pluginCategory` IDL SYMBOL, joined
	// in from the deployed $PMM module catalog by SetPluginTypes. It is NOT
	// registry-owned state and is never written back to catalog.json: a second
	// stored copy of a category is a second thing that can be wrong.
	//
	// Empty means the catalog declared nothing for this ID. Callers must map
	// that to Unspecified explicitly — never to the enum's zero value, which is
	// Sensor.
	PluginType string

	encryptedPath string
	keyPath       string
	plainPath     string

	retainedVersions []*PluginAsset

	runtimeStatus string
	statusMessage string
}

// EncryptedPluginUpload describes a module-delivery artifact that has already
// been protected for remote delivery and should replace the current catalog
// entry for the same plugin ID.
type EncryptedPluginUpload struct {
	ID                 string
	Version            string
	RequiredScope      string
	EncryptedBundle    []byte
	KeyMaterial        []byte
	ContentType        string
	CacheControl       string
	AllowedXpubs       []string
	Dependencies       []PluginDependencyRef
	MaxGrantTimeoutMs  int64
	GrantPolicy        string
	SignatureHex       string
	SignerPubKeyHex    string
	UploadedAtOverride string
}

func (a *PluginAsset) clone() *PluginAsset {
	if a == nil {
		return nil
	}
	cp := *a
	if len(a.AllowedXpubs) > 0 {
		cp.AllowedXpubs = append([]string(nil), a.AllowedXpubs...)
	}
	cp.Dependencies = cloneDependencies(a.Dependencies)
	if len(a.retainedVersions) > 0 {
		cp.retainedVersions = make([]*PluginAsset, len(a.retainedVersions))
		for i, prev := range a.retainedVersions {
			cp.retainedVersions[i] = prev.clone()
		}
	}
	return &cp
}

func (a *PluginAsset) RequiredScopeOrDefault() string {
	if a == nil {
		return defaultPluginRequiredScope
	}
	requiredScope := strings.TrimSpace(a.RequiredScope)
	if requiredScope == "" {
		return defaultPluginRequiredScope
	}
	return requiredScope
}

func (a *PluginAsset) GrantTimeoutLimitMs() uint64 {
	if a == nil || a.MaxGrantTimeoutMs <= 0 {
		return uint64(defaultMaxGrantTimeoutMs)
	}
	return uint64(a.MaxGrantTimeoutMs)
}

func (a *PluginAsset) Descriptor() PluginDescriptor {
	status := strings.TrimSpace(a.runtimeStatus)
	if status == "" {
		status = pluginRuntimeStatusStopped
	}
	return PluginDescriptor{
		ID:              a.ID,
		Version:         a.Version,
		PluginType:      a.PluginType,
		RequiredScope:   a.RequiredScope,
		ContentType:     a.ContentType,
		CacheControl:    a.CacheControl,
		BundleSHA256:    a.BundleSHA256,
		SizeBytes:       a.SizeBytes,
		SignatureHex:    a.SignatureHex,
		SignerPubKeyHex: a.SignerPubKeyHex,
		UploadedAt:      a.UploadedAt,
		Status:          status,
		StatusMessage:   strings.TrimSpace(a.statusMessage),
		GrantPolicy:     strings.TrimSpace(a.GrantPolicy),
	}
}

// PluginRegistry manages encrypted plugin artifacts and key material pointers.
type PluginRegistry struct {
	rootPath string

	mu     sync.RWMutex
	assets map[string]*PluginAsset

	// grantPolicy is the operator's grant-policy.json, loaded once beside
	// catalog.json. Never nil after LoadPluginRegistry.
	grantPolicy *GrantPolicyConfig

	// pluginTypes is PLUGIN_ID -> declared `pluginCategory` symbol, joined in
	// from the deployed $PMM module catalog. Guarded by mu with the assets.
	pluginTypes map[string]string
}

// SetPluginTypes installs the PLUGIN_ID -> PLUGIN_TYPE join read from the
// deployed $PMM module catalog, replacing any previous set.
//
// The registry stores modules; it does not decide their families. This is the
// seam where the one declared truth is handed to it, so that every asset the
// registry hands out carries the SAME category the $PMM manifest publishes.
// Re-callable: a re-staged catalog re-declares categories without a restart.
func (r *PluginRegistry) SetPluginTypes(types map[string]string) {
	if r == nil {
		return
	}
	next := make(map[string]string, len(types))
	for id, declared := range types {
		normalizedID := strings.TrimSpace(id)
		normalizedType := strings.TrimSpace(declared)
		if normalizedID == "" || normalizedType == "" {
			continue
		}
		next[normalizedID] = normalizedType
	}
	r.mu.Lock()
	r.pluginTypes = next
	r.mu.Unlock()
}

// GrantPolicyConfig returns the loaded operator grant policy. It is never nil,
// so a caller that skipped LoadPluginRegistry still resolves to the fail-closed
// built-in default rather than to "no policy".
func (r *PluginRegistry) GrantPolicyConfig() *GrantPolicyConfig {
	if r == nil || r.grantPolicy == nil {
		return &GrantPolicyConfig{}
	}
	return r.grantPolicy
}

// PublicationDecision resolves the admit-point ruling for one module ID.
func (r *PluginRegistry) PublicationDecision(id string) (PublicationDecision, bool) {
	asset, ok := r.Get(id)
	if !ok {
		return PublicationDecision{}, false
	}
	return EvaluatePublication(asset, r.GrantPolicyConfig()), true
}

// EffectiveGrantPolicy names the policy in force for a module ID, for audit
// lines. An unknown module resolves to "" so the log prints "-" and not a
// policy the node never applied.
func (r *PluginRegistry) EffectiveGrantPolicy(id string) string {
	decision, ok := r.PublicationDecision(id)
	if !ok {
		return ""
	}
	return decision.Policy
}

// SetRuntimeStatus updates runtime status for a catalog plugin.
func (r *PluginRegistry) SetRuntimeStatus(id, status, message string) error {
	normalized := strings.TrimSpace(id)
	if normalized == "" {
		return errors.New("plugin id is required")
	}
	if status = strings.TrimSpace(status); status == "" {
		status = pluginRuntimeStatusStopped
	}
	if r == nil {
		return errors.New("plugin registry is nil")
	}
	message = strings.TrimSpace(message)

	r.mu.Lock()
	defer r.mu.Unlock()

	asset, ok := r.assets[normalized]
	if !ok {
		return os.ErrNotExist
	}
	asset.runtimeStatus = status
	asset.statusMessage = message
	return nil
}

// RuntimeStatus reports the current runtime status for a catalog plugin.
func (r *PluginRegistry) RuntimeStatus(id string) (string, string, bool) {
	asset, ok := r.Get(id)
	if !ok {
		return pluginRuntimeStatusStopped, "", false
	}
	status := strings.TrimSpace(asset.runtimeStatus)
	if status == "" {
		status = pluginRuntimeStatusStopped
	}
	return status, strings.TrimSpace(asset.statusMessage), true
}

// IsEncrypted reports whether a catalog entry stores encrypted bytes.
func (r *PluginRegistry) IsEncrypted(id string) (bool, error) {
	asset, ok := r.Get(id)
	if !ok {
		return false, os.ErrNotExist
	}
	return strings.TrimSpace(asset.keyPath) != "", nil
}

// LoadPluginRegistry loads plugin catalog and validates each entry.
// Missing catalog is treated as empty plugin registry.
func LoadPluginRegistry(rootPath string) (*PluginRegistry, error) {
	root := strings.TrimSpace(rootPath)
	if root == "" {
		return nil, errors.New("plugin root path is required")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve plugin root: %w", err)
	}
	if err := os.MkdirAll(rootAbs, 0700); err != nil {
		return nil, fmt.Errorf("create plugin root: %w", err)
	}

	grantPolicy, err := LoadGrantPolicyConfig(rootAbs)
	if err != nil {
		return nil, err
	}

	reg := &PluginRegistry{
		rootPath:    rootAbs,
		assets:      make(map[string]*PluginAsset),
		grantPolicy: grantPolicy,
	}

	catalogPath := filepath.Join(rootAbs, defaultPluginCatalogFile)
	data, err := os.ReadFile(catalogPath)
	if err != nil {
		if os.IsNotExist(err) {
			return reg, nil
		}
		return nil, fmt.Errorf("read plugin catalog: %w", err)
	}

	var catalog PluginCatalogFile
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, fmt.Errorf("decode plugin catalog: %w", err)
	}

	for _, entry := range catalog.Plugins {
		asset, err := validateCatalogEntry(rootAbs, entry)
		if err != nil {
			return nil, fmt.Errorf("plugin %q invalid: %w", entry.ID, err)
		}
		reg.assets[asset.ID] = asset
	}

	return reg, nil
}

// RootPath returns the absolute plugin root directory for this registry.
func (r *PluginRegistry) RootPath() string {
	if r == nil {
		return ""
	}
	return r.rootPath
}

// Count returns the number of configured plugin assets.
func (r *PluginRegistry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.assets)
}

// ListPublic returns safe, cache-friendly plugin metadata.
func (r *PluginRegistry) ListPublic() []PluginDescriptor {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]PluginDescriptor, 0, len(r.assets))
	for _, asset := range r.assets {
		out = append(out, asset.Descriptor())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns a clone of plugin metadata.
func (r *PluginRegistry) Get(id string) (*PluginAsset, bool) {
	if r == nil {
		return nil, false
	}
	normalized := strings.TrimSpace(id)
	if normalized == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	asset, ok := r.assets[normalized]
	if !ok {
		return nil, false
	}
	clone := asset.clone()
	// Stamped on the OUTGOING copy only. The stored asset stays free of it, so
	// saveCatalogLocked can never persist a shadow copy of the $PMM catalog's
	// category into catalog.json.
	clone.PluginType = r.pluginTypes[normalized]
	return clone, true
}

// RetainedVersions returns clones of the module's retained superseded versions,
// newest first, bounded by grant-policy.json retain_previous_versions (stack #2678).
// Each returned asset inherits the module's current access policy, allowed
// xpubs, scope, dependencies, and plugin type so entitlement revocations and
// lockdowns apply uniformly to every retained version.
func (r *PluginRegistry) RetainedVersions(id string) []*PluginAsset {
	if r == nil {
		return nil
	}
	normalized := strings.TrimSpace(id)
	if normalized == "" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	current, ok := r.assets[normalized]
	if !ok || len(current.retainedVersions) == 0 {
		return nil
	}
	limit := r.grantPolicy.RetainPreviousVersions(normalized)
	if limit <= 0 {
		return nil
	}
	out := make([]*PluginAsset, 0, min(limit, len(current.retainedVersions)))
	for _, prev := range current.retainedVersions {
		if prev == nil || prev.Version == current.Version {
			continue
		}
		cp := prev.clone()
		cp.ID = current.ID
		cp.RequiredScope = current.RequiredScope
		cp.ContentType = current.ContentType
		cp.CacheControl = current.CacheControl
		cp.AllowedXpubs = append([]string(nil), current.AllowedXpubs...)
		cp.Dependencies = cloneDependencies(current.Dependencies)
		cp.MaxGrantTimeoutMs = current.MaxGrantTimeoutMs
		cp.GrantPolicy = current.GrantPolicy
		cp.PluginType = r.pluginTypes[normalized]
		cp.retainedVersions = nil
		out = append(out, cp)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// IsActiveVersionKeyID reports whether keyID (<moduleID>:<version>) is either
// the module's current version or one of its policy-retained previous versions.
func (r *PluginRegistry) IsActiveVersionKeyID(id, keyID string) bool {
	if r == nil {
		return false
	}
	normalized := strings.TrimSpace(id)
	keyID = strings.TrimSpace(keyID)
	if normalized == "" || keyID == "" {
		return false
	}
	asset, ok := r.Get(normalized)
	if !ok {
		return false
	}
	if normalized+":"+strings.TrimSpace(asset.Version) == keyID {
		return true
	}
	for _, prev := range r.RetainedVersions(normalized) {
		if normalized+":"+strings.TrimSpace(prev.Version) == keyID {
			return true
		}
	}
	return false
}

// ReadEncryptedBundleVersion reads the encrypted bundle bytes for a specific
// version of id (either current or retained).
func (r *PluginRegistry) ReadEncryptedBundleVersion(id, version string) ([]byte, *PluginAsset, error) {
	asset, ok := r.resolveVersionAsset(id, version)
	if !ok {
		return nil, nil, os.ErrNotExist
	}
	bundlePath := asset.encryptedPath
	if bundlePath == "" {
		bundlePath = asset.plainPath
	}
	if bundlePath == "" {
		return nil, nil, fmt.Errorf("plugin %q version %q has no bundle path", id, version)
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return nil, nil, fmt.Errorf("read plugin %q version %q: %w", id, version, err)
	}
	return data, asset, nil
}

// ReadBundleKeyVersion reads the 96-byte X25519+ML-KEM-768 content key for a
// specific version of id (either current or retained).
func (r *PluginRegistry) ReadBundleKeyVersion(id, version string) ([]byte, error) {
	asset, ok := r.resolveVersionAsset(id, version)
	if !ok {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(asset.keyPath)
	if err != nil {
		return nil, fmt.Errorf("read key material for plugin %q version %q: %w", id, version, err)
	}
	key, err := parseBundleKey(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid key material for plugin %q version %q: %w", id, version, err)
	}
	return key, nil
}

func (r *PluginRegistry) resolveVersionAsset(id, version string) (*PluginAsset, bool) {
	if r == nil {
		return nil, false
	}
	normalized := strings.TrimSpace(id)
	version = strings.TrimSpace(version)
	if normalized == "" || version == "" {
		return nil, false
	}
	current, ok := r.Get(normalized)
	if !ok {
		return nil, false
	}
	if strings.TrimSpace(current.Version) == version {
		return current, true
	}
	for _, prev := range r.RetainedVersions(normalized) {
		if strings.TrimSpace(prev.Version) == version {
			return prev, true
		}
	}
	return nil, false
}

// ReadEncryptedBundle reads plugin bytes (encrypted or plain).
func (r *PluginRegistry) ReadEncryptedBundle(id string) ([]byte, *PluginAsset, error) {
	asset, ok := r.Get(id)
	if !ok {
		return nil, nil, os.ErrNotExist
	}
	bundlePath := asset.encryptedPath
	if bundlePath == "" {
		bundlePath = asset.plainPath
	}
	if bundlePath == "" {
		return nil, nil, fmt.Errorf("plugin %q has no bundle path", id)
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return nil, nil, fmt.Errorf("read plugin %q: %w", id, err)
	}
	return data, asset, nil
}

// DecryptBundle reads a plugin artifact and decrypts it. Plain assets are
// returned as-is.
//
// The only encrypted artifact is the SDS protected publication (space-data-module-sdk
// encryptBytesForRecipient): it ends in the "$REC" footer and is sealed to the
// per-plugin 96-byte X25519+ML-KEM-768 `bundle.key` beside it, which this method
// resolves itself via ReadBundleKey. The classical X25519 bundles (the 0x02 "V2"
// marker and the raw ECIES "V1" layout) are refused, never opened (#1652).
func (r *PluginRegistry) DecryptBundle(id string) ([]byte, error) {
	data, asset, err := r.ReadEncryptedBundle(id)
	if err != nil {
		return nil, err
	}
	if asset == nil {
		return nil, os.ErrNotExist
	}
	if asset.encryptedPath == "" {
		return data, nil
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("plugin %q bundle is empty", id)
	}
	if !hasPublicationTrailer(data) {
		return nil, fmt.Errorf("plugin %q is not a protected publication (re-encrypt it with encryptBytesForRecipient to its 1216-byte hybrid key): %w", id, pqcrypto.ErrClassicalRefused)
	}
	bundleKey, keyErr := r.ReadBundleKey(id)
	if keyErr != nil {
		return nil, fmt.Errorf("plugin %q is a protected publication but its bundle key is unusable: %w", id, keyErr)
	}
	defer zeroBytes(bundleKey)
	decrypted, decErr := decryptProtectedPublication(data, bundleKey)
	if decErr != nil {
		return nil, fmt.Errorf("plugin %q failed to decrypt (protected publication): %w", id, decErr)
	}
	return decrypted, nil
}

// DecryptStagedArtifactEnvelope decrypts a staged JSON artifact envelope
// (space-data-module-sdk encryptBytesForRecipient, ProtectedDeliveryScheme) into
// raw WASM/plugin bytes with the recipient's 96-byte X25519+ML-KEM-768 seed.
// Any other scheme, including the classical "ecies-x25519-hkdf-sha256-aes-256-gcm",
// is refused.
func DecryptStagedArtifactEnvelope(envelopeJSON []byte, recipientSeed []byte) ([]byte, error) {
	if len(recipientSeed) != pqcrypto.HybridSeedSize {
		return nil, fmt.Errorf("invalid recipient key: expected the %d-byte X25519+ML-KEM-768 seed, got %d bytes: %w", pqcrypto.HybridSeedSize, len(recipientSeed), pqcrypto.ErrClassicalRefused)
	}
	if len(envelopeJSON) == 0 {
		return nil, errors.New("encrypted artifact envelope is empty")
	}
	var envelope protectedDeliveryEnvelope
	if err := json.Unmarshal(envelopeJSON, &envelope); err != nil {
		return nil, fmt.Errorf("decode envelope json: %w", err)
	}
	if scheme := strings.TrimSpace(envelope.Scheme); scheme != ProtectedDeliveryScheme {
		return nil, fmt.Errorf("unsupported envelope scheme %q (only %s): %w", scheme, ProtectedDeliveryScheme, pqcrypto.ErrClassicalRefused)
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimSpace(envelope.ProtectedBlobBase64))
	if err != nil || len(blob) == 0 {
		return nil, errors.New("envelope protectedBlobBase64 is missing or not base64")
	}
	return DecryptProtectedPublication(blob, recipientSeed)
}

// ReadBundleKey reads and normalizes the plugin's 96-byte X25519+ML-KEM-768 content key.
func (r *PluginRegistry) ReadBundleKey(id string) ([]byte, error) {
	asset, ok := r.Get(id)
	if !ok {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(asset.keyPath)
	if err != nil {
		return nil, fmt.Errorf("read key material for plugin %q: %w", id, err)
	}
	key, err := parseBundleKey(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid key material for plugin %q: %w", id, err)
	}
	return key, nil
}

func DefaultPluginRoot(baseDataPath string) string {
	return filepath.Join(baseDataPath, "license", defaultPluginRootDirName)
}

func validateCatalogEntry(rootAbs string, entry PluginCatalogEntry) (*PluginAsset, error) {
	id := strings.TrimSpace(entry.ID)
	if id == "" {
		return nil, errors.New("id is required")
	}
	if !pluginIDPattern.MatchString(id) {
		return nil, errors.New("id contains invalid characters")
	}
	version := strings.TrimSpace(entry.Version)
	if version == "" {
		return nil, errors.New("version is required")
	}
	requiredScope := strings.TrimSpace(entry.RequiredScope)
	if requiredScope == "" {
		requiredScope = defaultPluginRequiredScope
	}
	contentType := strings.TrimSpace(entry.ContentType)
	if contentType == "" {
		contentType = defaultPluginContentType
	}
	cacheControl := strings.TrimSpace(entry.CacheControl)
	if cacheControl == "" {
		cacheControl = defaultPluginCacheControl
	}

	asset := &PluginAsset{
		ID:                id,
		Version:           version,
		RequiredScope:     requiredScope,
		ContentType:       contentType,
		CacheControl:      cacheControl,
		MaxGrantTimeoutMs: entry.MaxGrantTimeoutMs,
		SignatureHex:      entry.SignatureHex,
		SignerPubKeyHex:   entry.SignerPubKeyHex,
		UploadedAt:        entry.UploadedAt,
	}
	grantPolicy, err := NormalizeGrantPolicy(entry.GrantPolicy)
	if err != nil {
		return nil, fmt.Errorf("grant_policy: %w", err)
	}
	asset.GrantPolicy = grantPolicy
	asset.AllowedXpubs = normalizeAllowedXpubs(entry.AllowedXpubs)
	asset.Dependencies = normalizeDependencies(entry.Dependencies)
	if asset.MaxGrantTimeoutMs < 0 {
		return nil, errors.New("max_grant_timeout_ms must be >= 0")
	}

	// Plain (uploaded) plugins have plain_path; encrypted have encrypted_path + key_path.
	if plainRel := strings.TrimSpace(entry.PlainPath); plainRel != "" {
		plainPath, err := resolveRelativePath(rootAbs, plainRel)
		if err != nil {
			return nil, fmt.Errorf("plain_path: %w", err)
		}
		info, err := os.Stat(plainPath)
		if err != nil {
			return nil, fmt.Errorf("stat plain_path: %w", err)
		}
		if info.IsDir() {
			return nil, errors.New("plain_path must be a file")
		}
		sum, err := hashFileSHA256(plainPath)
		if err != nil {
			return nil, fmt.Errorf("hash plain_path: %w", err)
		}
		asset.plainPath = plainPath
		asset.BundleSHA256 = sum
		asset.SizeBytes = info.Size()
		return asset, nil
	}

	encryptedPath, err := resolveRelativePath(rootAbs, entry.EncryptedPath)
	if err != nil {
		return nil, fmt.Errorf("encrypted_path: %w", err)
	}
	keyPath, err := resolveRelativePath(rootAbs, entry.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("key_path: %w", err)
	}

	info, err := os.Stat(encryptedPath)
	if err != nil {
		return nil, fmt.Errorf("stat encrypted_path: %w", err)
	}
	if info.IsDir() {
		return nil, errors.New("encrypted_path must be a file")
	}
	sum, err := hashFileSHA256(encryptedPath)
	if err != nil {
		return nil, fmt.Errorf("hash encrypted_path: %w", err)
	}
	if keyInfo, err := os.Stat(keyPath); err != nil {
		return nil, fmt.Errorf("stat key_path: %w", err)
	} else if keyInfo.IsDir() {
		return nil, errors.New("key_path must be a file")
	}

	asset.encryptedPath = encryptedPath
	asset.keyPath = keyPath
	asset.BundleSHA256 = sum
	asset.SizeBytes = info.Size()
	if len(entry.RetainedVersions) > 0 {
		seenVersions := map[string]struct{}{asset.Version: {}}
		for i, prevEntry := range entry.RetainedVersions {
			prevVersion := strings.TrimSpace(prevEntry.Version)
			if prevVersion == "" {
				return nil, fmt.Errorf("retained_versions[%d]: version is required", i)
			}
			if _, dup := seenVersions[prevVersion]; dup {
				continue
			}
			prevEncPath, err := resolveRelativePath(rootAbs, prevEntry.EncryptedPath)
			if err != nil {
				return nil, fmt.Errorf("retained_versions[%d] (%s) encrypted_path: %w", i, prevVersion, err)
			}
			prevKeyPath, err := resolveRelativePath(rootAbs, prevEntry.KeyPath)
			if err != nil {
				return nil, fmt.Errorf("retained_versions[%d] (%s) key_path: %w", i, prevVersion, err)
			}
			prevInfo, err := os.Stat(prevEncPath)
			if err != nil {
				return nil, fmt.Errorf("retained_versions[%d] (%s) stat encrypted_path: %w", i, prevVersion, err)
			}
			if prevInfo.IsDir() {
				return nil, fmt.Errorf("retained_versions[%d] (%s) encrypted_path must be a file", i, prevVersion)
			}
			prevSum, err := hashFileSHA256(prevEncPath)
			if err != nil {
				return nil, fmt.Errorf("retained_versions[%d] (%s) hash encrypted_path: %w", i, prevVersion, err)
			}
			if prevKeyInfo, err := os.Stat(prevKeyPath); err != nil {
				return nil, fmt.Errorf("retained_versions[%d] (%s) stat key_path: %w", i, prevVersion, err)
			} else if prevKeyInfo.IsDir() {
				return nil, fmt.Errorf("retained_versions[%d] (%s) key_path must be a file", i, prevVersion)
			}
			seenVersions[prevVersion] = struct{}{}
			asset.retainedVersions = append(asset.retainedVersions, &PluginAsset{
				ID:                asset.ID,
				Version:           prevVersion,
				RequiredScope:     asset.RequiredScope,
				ContentType:       asset.ContentType,
				CacheControl:      asset.CacheControl,
				BundleSHA256:      prevSum,
				SizeBytes:         prevInfo.Size(),
				AllowedXpubs:      append([]string(nil), asset.AllowedXpubs...),
				Dependencies:      cloneDependencies(asset.Dependencies),
				MaxGrantTimeoutMs: asset.MaxGrantTimeoutMs,
				GrantPolicy:       asset.GrantPolicy,
				SignatureHex:      strings.TrimSpace(prevEntry.SignatureHex),
				SignerPubKeyHex:   strings.TrimSpace(prevEntry.SignerPubKeyHex),
				UploadedAt:        strings.TrimSpace(prevEntry.UploadedAt),
				encryptedPath:     prevEncPath,
				keyPath:           prevKeyPath,
			})
		}
	}
	return asset, nil
}

// AddPlugin writes a plain (unencrypted) WASM bundle to the registry.
func (r *PluginRegistry) AddPlugin(id, version string, wasmData []byte, signatureHex, signerPubKeyHex string) (*PluginAsset, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("plugin id is required")
	}
	if !pluginIDPattern.MatchString(id) {
		return nil, errors.New("plugin id contains invalid characters")
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return nil, errors.New("version is required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	pluginDir := filepath.Join(r.rootPath, id)
	if err := os.MkdirAll(pluginDir, 0700); err != nil {
		return nil, fmt.Errorf("create plugin directory: %w", err)
	}

	bundlePath := filepath.Join(pluginDir, "bundle.wasm")
	if err := os.WriteFile(bundlePath, wasmData, 0600); err != nil {
		return nil, fmt.Errorf("write plugin bundle: %w", err)
	}

	h := sha256.Sum256(wasmData)

	asset := &PluginAsset{
		ID:              id,
		Version:         version,
		RequiredScope:   defaultPluginRequiredScope,
		ContentType:     defaultPluginContentType,
		CacheControl:    defaultPluginCacheControl,
		BundleSHA256:    hex.EncodeToString(h[:]),
		SizeBytes:       int64(len(wasmData)),
		SignatureHex:    signatureHex,
		SignerPubKeyHex: signerPubKeyHex,
		UploadedAt:      time.Now().UTC().Format(time.RFC3339),
		plainPath:       bundlePath,
	}

	r.assets[id] = asset
	if err := r.saveCatalogLocked(); err != nil {
		// Roll back on catalog save failure.
		delete(r.assets, id)
		_ = os.Remove(bundlePath)
		return nil, fmt.Errorf("save catalog: %w", err)
	}
	return asset.clone(), nil
}

// AddEncryptedPlugin atomically writes an encrypted module artifact and its key
// material, replacing any current catalog entry with the same ID.
func (r *PluginRegistry) AddEncryptedPlugin(upload EncryptedPluginUpload) (*PluginAsset, error) {
	if r == nil {
		return nil, errors.New("plugin registry is nil")
	}
	id := strings.TrimSpace(upload.ID)
	if id == "" {
		return nil, errors.New("plugin id is required")
	}
	if !pluginIDPattern.MatchString(id) {
		return nil, errors.New("plugin id contains invalid characters")
	}
	version := strings.TrimSpace(upload.Version)
	if version == "" {
		return nil, errors.New("version is required")
	}
	if len(upload.EncryptedBundle) == 0 {
		return nil, errors.New("encrypted bundle is required")
	}
	if _, err := parseBundleKey(upload.KeyMaterial); err != nil {
		return nil, fmt.Errorf("key material: %w", err)
	}
	requiredScope := strings.TrimSpace(upload.RequiredScope)
	if requiredScope == "" {
		requiredScope = defaultPluginRequiredScope
	}
	contentType := strings.TrimSpace(upload.ContentType)
	if contentType == "" {
		contentType = defaultPluginContentType
	}
	cacheControl := strings.TrimSpace(upload.CacheControl)
	if cacheControl == "" {
		cacheControl = defaultPluginCacheControl
	}
	allowedXpubs := normalizeAllowedXpubs(upload.AllowedXpubs)
	dependencies := normalizeDependencies(upload.Dependencies)
	if upload.MaxGrantTimeoutMs < 0 {
		return nil, errors.New("max_grant_timeout_ms must be >= 0")
	}
	grantPolicy, err := NormalizeGrantPolicy(upload.GrantPolicy)
	if err != nil {
		return nil, fmt.Errorf("grant_policy: %w", err)
	}
	if err := r.grantPolicy.CheckPublish(id, grantPolicy, allowedXpubs); err != nil {
		return nil, err
	}
	uploadedAt := strings.TrimSpace(upload.UploadedAtOverride)
	if uploadedAt == "" {
		uploadedAt = time.Now().UTC().Format(time.RFC3339)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	pluginDir := filepath.Join(r.rootPath, id)
	if err := os.MkdirAll(pluginDir, 0700); err != nil {
		return nil, fmt.Errorf("create plugin directory: %w", err)
	}

	previous := r.assets[id]
	retainLimit := r.grantPolicy.RetainPreviousVersions(id)
	var retained []*PluginAsset
	var prunedDirs []string
	if retainLimit > 0 && previous != nil {
		retainedRoot := filepath.Join(pluginDir, "retained")
		seenVersions := map[string]struct{}{version: {}}
		if previous.Version != "" && previous.Version != version && previous.encryptedPath != "" && previous.keyPath != "" {
			prevBundleBytes, err := os.ReadFile(previous.encryptedPath)
			if err != nil {
				return nil, fmt.Errorf("snapshot previous bundle for %q %q: %w", id, previous.Version, err)
			}
			prevKeyBytes, err := os.ReadFile(previous.keyPath)
			if err != nil {
				return nil, fmt.Errorf("snapshot previous key for %q %q: %w", id, previous.Version, err)
			}
			prevDir := filepath.Join(retainedRoot, retainedVersionDirName(previous.Version))
			if err := os.MkdirAll(prevDir, 0700); err != nil {
				return nil, fmt.Errorf("create retained version dir for %q %q: %w", id, previous.Version, err)
			}
			prevEncPath := filepath.Join(prevDir, "bundle.wasm.enc")
			prevKeyPath := filepath.Join(prevDir, "bundle.key")
			if err := writeFileAtomic(prevEncPath, prevBundleBytes, 0600); err != nil {
				return nil, fmt.Errorf("write retained bundle for %q %q: %w", id, previous.Version, err)
			}
			if err := writeFileAtomic(prevKeyPath, prevKeyBytes, 0600); err != nil {
				return nil, fmt.Errorf("write retained key for %q %q: %w", id, previous.Version, err)
			}
			snap := previous.clone()
			snap.encryptedPath = prevEncPath
			snap.keyPath = prevKeyPath
			snap.retainedVersions = nil
			retained = append(retained, snap)
			seenVersions[previous.Version] = struct{}{}
		}
		for _, old := range previous.retainedVersions {
			if old == nil || old.Version == "" {
				continue
			}
			if _, dup := seenVersions[old.Version]; dup {
				if old.Version == version && old.encryptedPath != "" {
					prunedDirs = append(prunedDirs, filepath.Dir(old.encryptedPath))
				}
				continue
			}
			if len(retained) < retainLimit {
				snap := old.clone()
				snap.retainedVersions = nil
				retained = append(retained, snap)
				seenVersions[old.Version] = struct{}{}
			} else if old.encryptedPath != "" {
				prunedDirs = append(prunedDirs, filepath.Dir(old.encryptedPath))
			}
		}
	} else if previous != nil && len(previous.retainedVersions) > 0 {
		for _, old := range previous.retainedVersions {
			if old != nil && old.encryptedPath != "" {
				prunedDirs = append(prunedDirs, filepath.Dir(old.encryptedPath))
			}
		}
	}

	encryptedPath := filepath.Join(pluginDir, "bundle.wasm.enc")
	keyPath := filepath.Join(pluginDir, "bundle.key")
	if err := writeFileAtomic(encryptedPath, upload.EncryptedBundle, 0600); err != nil {
		return nil, fmt.Errorf("write encrypted bundle: %w", err)
	}
	if err := writeFileAtomic(keyPath, upload.KeyMaterial, 0600); err != nil {
		return nil, fmt.Errorf("write key material: %w", err)
	}

	h := sha256.Sum256(upload.EncryptedBundle)
	asset := &PluginAsset{
		ID:                id,
		Version:           version,
		RequiredScope:     requiredScope,
		ContentType:       contentType,
		CacheControl:      cacheControl,
		BundleSHA256:      hex.EncodeToString(h[:]),
		SizeBytes:         int64(len(upload.EncryptedBundle)),
		AllowedXpubs:      allowedXpubs,
		Dependencies:      dependencies,
		MaxGrantTimeoutMs: upload.MaxGrantTimeoutMs,
		GrantPolicy:       grantPolicy,
		SignatureHex:      strings.TrimSpace(upload.SignatureHex),
		SignerPubKeyHex:   strings.TrimSpace(upload.SignerPubKeyHex),
		UploadedAt:        uploadedAt,
		encryptedPath:     encryptedPath,
		keyPath:           keyPath,
		retainedVersions:  retained,
	}

	r.assets[id] = asset
	if err := r.saveCatalogLocked(); err != nil {
		if previous == nil {
			delete(r.assets, id)
		} else {
			r.assets[id] = previous
		}
		return nil, err
	}
	retainedRoot := filepath.Join(pluginDir, "retained")
	for _, dir := range prunedDirs {
		if strings.HasPrefix(filepath.Clean(dir), filepath.Clean(retainedRoot)+string(filepath.Separator)) {
			_ = os.RemoveAll(dir)
		}
	}
	return asset.clone(), nil
}

// retainedVersionDirName turns a version string into a collision-free,
// filesystem-safe directory name under plugins/<id>/retained/.
func retainedVersionDirName(version string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(version) {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	safe := strings.Trim(b.String(), ".")
	sum := sha256.Sum256([]byte(version))
	shortHash := hex.EncodeToString(sum[:6])
	if safe == "" {
		return shortHash
	}
	if len(safe) > 48 {
		safe = safe[:48]
	}
	return safe + "-" + shortHash
}

// ChangeAllowedXpubs adds entitle to and removes revoke from the allowed_xpubs
// of every named module, persists catalog.json, and returns the changed
// assets. The encrypted bytes and their content keys are left as published, so
// re-provisioning a changed module into the licensing runtime re-sends the
// same publication under the new list.
//
// All modules change or none do. A change that would leave a module
// unpublishable (an allowlist with nobody on it) is refused: the host would
// stop provisioning the module, but the key server keeps the publication it
// already holds, with the old list, until it is reconfigured. Entitle the
// replacement accounts first, then revoke.
func (r *PluginRegistry) ChangeAllowedXpubs(moduleIDs, entitle, revoke []string) ([]*PluginAsset, error) {
	if r == nil {
		return nil, errors.New("plugin registry is nil")
	}
	ids := normalizeAllowedXpubs(moduleIDs)
	if len(ids) == 0 {
		return nil, errors.New("at least one module id is required")
	}
	removed := make(map[string]struct{}, len(revoke))
	for _, xpub := range normalizeAllowedXpubs(revoke) {
		removed[xpub] = struct{}{}
	}
	added := normalizeAllowedXpubs(entitle)

	r.mu.Lock()
	defer r.mu.Unlock()

	next := make([]*PluginAsset, 0, len(ids))
	for _, id := range ids {
		current, ok := r.assets[id]
		if !ok {
			return nil, fmt.Errorf("module %q is not in this provider's catalog", id)
		}
		if strings.TrimSpace(current.keyPath) == "" {
			return nil, fmt.Errorf("module %q is not an encrypted module; it has no lease to change", id)
		}
		allowed := make([]string, 0, len(current.AllowedXpubs)+len(added))
		for _, xpub := range current.AllowedXpubs {
			if _, drop := removed[xpub]; !drop {
				allowed = append(allowed, xpub)
			}
		}
		changed := current.clone()
		changed.AllowedXpubs = normalizeAllowedXpubs(append(allowed, added...))
		if err := r.grantPolicy.CheckPublish(id, changed.GrantPolicy, changed.AllowedXpubs); err != nil {
			return nil, err
		}
		if decision := EvaluatePublication(changed, r.grantPolicy); !decision.Publish {
			return nil, fmt.Errorf(
				"module %q would be left with no entitled account (grant policy %q from %s); "+
					"the key server would keep serving its current list until a restart. Entitle an account before revoking the last one",
				id, decision.Policy, decision.Source,
			)
		}
		next = append(next, changed)
	}

	previous := make(map[string]*PluginAsset, len(next))
	for _, asset := range next {
		previous[asset.ID] = r.assets[asset.ID]
		r.assets[asset.ID] = asset
	}
	if err := r.saveCatalogLocked(); err != nil {
		for id, asset := range previous {
			r.assets[id] = asset
		}
		return nil, fmt.Errorf("save catalog: %w", err)
	}
	out := make([]*PluginAsset, 0, len(next))
	for _, asset := range next {
		out = append(out, asset.clone())
	}
	return out, nil
}

// saveCatalogLocked writes catalog.json from the current in-memory assets.
// Caller must hold r.mu.
func (r *PluginRegistry) saveCatalogLocked() error {
	entries := make([]PluginCatalogEntry, 0, len(r.assets))
	for _, a := range r.assets {
		entry := PluginCatalogEntry{
			ID:                a.ID,
			Version:           a.Version,
			RequiredScope:     a.RequiredScope,
			ContentType:       a.ContentType,
			CacheControl:      a.CacheControl,
			AllowedXpubs:      append([]string(nil), a.AllowedXpubs...),
			Dependencies:      cloneDependencies(a.Dependencies),
			MaxGrantTimeoutMs: a.MaxGrantTimeoutMs,
			GrantPolicy:       a.GrantPolicy,
			SignatureHex:      a.SignatureHex,
			SignerPubKeyHex:   a.SignerPubKeyHex,
			UploadedAt:        a.UploadedAt,
		}
		if a.plainPath != "" {
			rel, err := filepath.Rel(r.rootPath, a.plainPath)
			if err != nil {
				return fmt.Errorf("relativize plain path for %q: %w", a.ID, err)
			}
			entry.PlainPath = rel
		} else {
			if a.encryptedPath != "" {
				rel, err := filepath.Rel(r.rootPath, a.encryptedPath)
				if err != nil {
					return fmt.Errorf("relativize encrypted path for %q: %w", a.ID, err)
				}
				entry.EncryptedPath = rel
			}
			if a.keyPath != "" {
				rel, err := filepath.Rel(r.rootPath, a.keyPath)
				if err != nil {
					return fmt.Errorf("relativize key path for %q: %w", a.ID, err)
				}
				entry.KeyPath = rel
			}
			for _, prev := range a.retainedVersions {
				if prev == nil || prev.encryptedPath == "" || prev.keyPath == "" {
					continue
				}
				encRel, err := filepath.Rel(r.rootPath, prev.encryptedPath)
				if err != nil {
					return fmt.Errorf("relativize retained encrypted path for %q %q: %w", a.ID, prev.Version, err)
				}
				keyRel, err := filepath.Rel(r.rootPath, prev.keyPath)
				if err != nil {
					return fmt.Errorf("relativize retained key path for %q %q: %w", a.ID, prev.Version, err)
				}
				entry.RetainedVersions = append(entry.RetainedVersions, PluginRetainedVersionEntry{
					Version:         prev.Version,
					EncryptedPath:   encRel,
					KeyPath:         keyRel,
					SignatureHex:    prev.SignatureHex,
					SignerPubKeyHex: prev.SignerPubKeyHex,
					UploadedAt:      prev.UploadedAt,
				})
			}
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })

	catalog := PluginCatalogFile{Plugins: entries}
	data, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal catalog: %w", err)
	}
	catalogPath := filepath.Join(r.rootPath, defaultPluginCatalogFile)
	return os.WriteFile(catalogPath, data, 0600)
}

// normalizeAllowedXpubs trims, drops empties, de-duplicates, and sorts the allowed
// requester xpubs. Unlike domains these are opaque, case-sensitive BIP-32
// identifiers, so no lowercasing or structural validation is applied.
func normalizeAllowedXpubs(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		xpub := strings.TrimSpace(value)
		if xpub == "" {
			continue
		}
		if _, ok := seen[xpub]; ok {
			continue
		}
		seen[xpub] = struct{}{}
		normalized = append(normalized, xpub)
	}
	sort.Strings(normalized)
	return normalized
}

// normalizeDependencies trims plugin IDs and version bounds, drops entries with
// an empty plugin ID, de-duplicates by plugin ID (last declaration wins so a
// later, tighter bound overrides an earlier one), and sorts by plugin ID so the
// emitted PLG.DEPENDENCIES vector is deterministic across publishes.
func normalizeDependencies(values []PluginDependencyRef) []PluginDependencyRef {
	if len(values) == 0 {
		return nil
	}
	index := make(map[string]int, len(values))
	normalized := make([]PluginDependencyRef, 0, len(values))
	for _, value := range values {
		pluginID := strings.TrimSpace(value.PluginID)
		if pluginID == "" {
			continue
		}
		dep := PluginDependencyRef{
			PluginID:   pluginID,
			MinVersion: strings.TrimSpace(value.MinVersion),
			MaxVersion: strings.TrimSpace(value.MaxVersion),
		}
		if pos, ok := index[pluginID]; ok {
			normalized[pos] = dep
			continue
		}
		index[pluginID] = len(normalized)
		normalized = append(normalized, dep)
	}
	if len(normalized) == 0 {
		return nil
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].PluginID < normalized[j].PluginID })
	return normalized
}

// cloneDependencies deep-copies a dependency slice. PluginDependencyRef holds
// only value fields, so a slice copy fully detaches it from the registry's
// stored slice.
func cloneDependencies(values []PluginDependencyRef) []PluginDependencyRef {
	if len(values) == 0 {
		return nil
	}
	return append([]PluginDependencyRef(nil), values...)
}

func resolveRelativePath(rootAbs, relPath string) (string, error) {
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		return "", errors.New("value is required")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("must be relative to plugin root")
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == string(filepath.Separator) {
		return "", errors.New("invalid relative path")
	}
	abs := filepath.Join(rootAbs, clean)
	abs = filepath.Clean(abs)
	prefix := rootAbs + string(filepath.Separator)
	if abs != rootAbs && !strings.HasPrefix(abs, prefix) {
		return "", errors.New("path escapes plugin root")
	}
	return abs, nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func parseBundleKey(raw []byte) ([]byte, error) {
	// The content key is the 96-byte X25519+ML-KEM-768 seed the module's
	// protected publication is sealed to ("x25519-ml-kem-768", #1652). A 32-byte
	// X25519 or AES key is classical and refused.
	okLen := func(n int) bool { return n == pqcrypto.HybridSeedSize }
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" {
		trimmedNoPrefix := strings.TrimPrefix(trimmed, "0x")
		if decoded, err := hex.DecodeString(trimmedNoPrefix); err == nil && okLen(len(decoded)) {
			return decoded, nil
		}
		for _, dec := range []func(string) ([]byte, error){
			base64.RawStdEncoding.DecodeString,
			base64.StdEncoding.DecodeString,
			base64.RawURLEncoding.DecodeString,
			base64.URLEncoding.DecodeString,
		} {
			decoded, err := dec(trimmed)
			if err == nil && okLen(len(decoded)) {
				return decoded, nil
			}
		}
	}
	if okLen(len(raw)) {
		return append([]byte(nil), raw...), nil
	}
	return nil, fmt.Errorf("key must be the 96-byte X25519+ML-KEM-768 content seed (raw, hex, or base64): %w", pqcrypto.ErrClassicalRefused)
}
