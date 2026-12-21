// Package update implements the signed SDN update lane for self-contained
// CLI bundles: manifest verification, staged payload management, and atomic
// bundle application with rollback. The manifest format and verification
// rules mirror desktop/src/sdn-updater/manifest.js and
// docs/sdn-signed-updater.md.
package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
)

const ManifestSchema = "org.spacedatanetwork.update.v1"

// TargetKindModuleUpdate is a target.kind value (G4) marking a manifest that
// delivers a targeted swap of one or more BUILT-IN module artifacts (e.g.
// flatsql) rather than a full bundle. It travels through the exact same
// signed-manifest + per-peer-encrypted carrier lane as a full-bundle update
// (see envelope.go / EncryptCarrierForRecipients); only Apply's install step
// differs (see ManifestModuleTarget and Manifest.IsModuleUpdate). A manifest
// also selects the targeted-swap path whenever Modules is non-empty, even if
// Target.Kind carries a different value — Kind and Modules are independent
// signals and either alone is sufficient.
const TargetKindModuleUpdate = "module-update"

type ManifestTarget struct {
	Platform string `json:"platform"`
	Arch     string `json:"arch"`
	Kind     string `json:"kind"`
}

// ManifestModuleTarget (G4) declares one built-in module artifact that a
// module-targeted update installs in place of a full bundle swap. Hash is
// the sha256 (lowercase hex) of the plaintext artifact bytes found at Path
// inside the decrypted/staged bundle payload; Path is the artifact's install
// location relative to the bundle root (e.g.
// "runtime/modules/flatsql/flatsql.wasm") and must stay inside the bundle
// root (validated with safeJoin both at manifest-validate time, structurally,
// and again at apply time against the real bundle root).
type ManifestModuleTarget struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	Path string `json:"path"`
}

type ManifestBundle struct {
	Hash   string `json:"hash"`
	Size   int64  `json:"size"`
	Format string `json:"format"`
}

type ManifestWasm struct {
	Hash string `json:"hash"`
}

type ManifestSigning struct {
	KeyID     string `json:"key_id"`
	Algorithm string `json:"algorithm"`
	PublicKey string `json:"public_key,omitempty"`
	Signature string `json:"signature"`

	// StatementDomain selects WHICH preimage the signature covers. It is the
	// update lane's half of the domain-separation contract introduced for
	// module artifacts (internal/sigdomain, Seal Council 2026-07-30) and is
	// carried INSIDE the signed document — CanonicalManifestBytes removes only
	// signing.signature — so it is covered by the signature it describes and
	// cannot be added, removed or altered in flight.
	//
	// Absent  -> LEGACY form: ed25519 over the canonical manifest bytes.
	// Present -> it must be EXACTLY sigdomain.DomainUpdateManifestV1, and the
	//            signature covers sigdomain.Statement(domain, sha256(canonical)).
	//
	// There is no third case and no fallback: see assertSignature.
	StatementDomain string `json:"statement_domain,omitempty"`

	// The ML-DSA proof-of-possession co-signature of the one-way Ed25519 ->
	// ML-DSA root rotation (legacy_bridge.go). Present ONLY on an Ed25519
	// manifest that replaces legacy roots with ML-DSA-65/87 trust_roots:
	// PQKeyID names one of those trust_roots, PQAlgorithm is ML-DSA-65 or
	// ML-DSA-87, and PQSignature covers the same SDN-UPDATE-MANIFEST-V1
	// statement as Signature. Like Signature, PQSignature is left out of the
	// canonical bytes; PQKeyID and PQAlgorithm are covered by both signatures.
	PQKeyID     string `json:"pq_key_id,omitempty"`
	PQAlgorithm string `json:"pq_algorithm,omitempty"`
	PQSignature string `json:"pq_signature,omitempty"`
}

type ManifestRollback struct {
	PreviousSequence *int64 `json:"previous_sequence,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// ManifestCompatibility carries host/runtime compatibility gates that must
// hold before an update is applied. MinKuboVersion is the G3 two-phase-apply
// gate: when set, the installed Kubo version (opts.InstalledKuboVersion at
// Validate time) must be >= this version or the manifest is rejected before
// any swap begins.
type ManifestCompatibility struct {
	MinKuboVersion string `json:"min_kubo_version,omitempty"`
	// BundleVersions names the binary builds a UI package was made for (the
	// bundle versions /api/v1/id reports). A UI package installs and serves
	// only on one of them; a node that has moved to a newer build serves that
	// build's own embedded UI instead (see uipackage.go).
	BundleVersions []string `json:"bundle_versions,omitempty"`
}

// Lineage values for ManifestProvenance.Lineage.
const (
	// LineageDescendant asserts the publisher proved this artifact's source
	// commit is a descendant of (or identical to) the commit the previously
	// published artifact was built from.
	LineageDescendant = "descendant"
	// LineageRollback asserts the opposite, DELIBERATELY: the operator named
	// the intent with an explicit flag at publish time.
	LineageRollback = "rollback"
	// LineageInitial is the first publish on a feed, with nothing to descend
	// from.
	LineageInitial = "initial"
)

// ManifestProvenance records WHERE an artifact came from, inside the signed
// document.
//
// Two near-misses on 2026-08-09 nearly installed a host-01 binary built from a
// branch that did not contain the fixes already live on that host (auth-CORS
// e8c20f48, then per-call e1c2bb2f). Nothing in the lane objected: both were
// well-formed, correctly signed, and carried a HIGHER sequence, because
// sequence is publish time and says nothing about code lineage. A human caught
// both.
//
// The ancestry test needs a git repository, which fleet hosts do not have. So
// the publisher — which does — performs it and records the verdict here, and
// the installer enforces the verdict rather than recomputing it. That is sound
// precisely because this struct lives INSIDE the signed manifest: the same
// signature that authorizes the bytes authorizes the claim about their
// lineage, and Lineage cannot be edited in flight any more than Bundle.Hash
// can.
//
// A rollback therefore stays possible and is never silent: it must be named at
// publish time and accepted again at install time (VerifyOptions.AllowRollback).
type ManifestProvenance struct {
	SourceRepository string `json:"source_repository,omitempty"`
	SourceCommit     string `json:"source_commit,omitempty"`
	// SupersedesCommit is the source commit of the artifact that was newest on
	// the feed when this one was published — the commit ancestry was tested
	// against.
	SupersedesCommit string `json:"supersedes_commit,omitempty"`
	Lineage          string `json:"lineage,omitempty"`
	RollbackReason   string `json:"rollback_reason,omitempty"`
	BinarySHA256     string `json:"binary_sha256,omitempty"`
	BinarySize       int64  `json:"binary_size,omitempty"`
}

type Manifest struct {
	Schema        string                 `json:"schema"`
	UpdateID      string                 `json:"update_id"`
	Version       string                 `json:"version"`
	Sequence      *int64                 `json:"sequence"`
	Channel       string                 `json:"channel"`
	CreatedAt     string                 `json:"created_at"`
	ExpiresAt     string                 `json:"expires_at"`
	Target        ManifestTarget         `json:"target"`
	Bundle        ManifestBundle         `json:"bundle"`
	Wasm          ManifestWasm           `json:"wasm"`
	Signing       ManifestSigning        `json:"signing"`
	Rollback      *ManifestRollback      `json:"rollback,omitempty"`
	Compatibility *ManifestCompatibility `json:"compatibility,omitempty"`
	// Provenance is optional and additive (see ManifestProvenance). Manifests
	// published before it existed simply carry no lineage assertion and are
	// treated as they always were.
	Provenance *ManifestProvenance `json:"provenance,omitempty"`
	// Modules (G4) is optional and additive: when non-empty it declares that
	// this update installs only the listed built-in module artifacts (a
	// targeted swap) instead of the full bundle. A manifest with no Modules
	// behaves exactly as before this field existed. Because
	// CanonicalManifestBytes canonicalizes the full generic JSON document
	// (not just the fields this struct models), adding this field is
	// signature-compatible: it is covered by the signature like any other
	// manifest field, old or new.
	Modules []ManifestModuleTarget `json:"modules,omitempty"`
	// Envelope (G2) is present when the published carrier is ciphertext: the
	// bundle was encrypted once under a fresh content key, and each row wraps
	// that key for one recipient node. It sits inside the signed document, so
	// the recipient set is authorized by the same signature as the bytes.
	Envelope *ManifestEnvelope `json:"envelope,omitempty"`
	// Flow (stack #3424) describes a signed flow bundle payload (runtime.wasm +
	// flow.json + config + capability approvals) delivered on the release
	// channel with target.kind == "flow-bundle".
	Flow *ManifestFlowPayload `json:"flow,omitempty"`
	// TrustRoots (trustroots.go) replaces the node's update roots once this
	// release's swap succeeds. Signed like every other field, so only a current
	// root can move the roots.
	TrustRoots TrustedRoots `json:"trust_roots,omitempty"`

	raw []byte
}

// ManifestEnvelope carries the wrapped content keys of an encrypted carrier.
// Context is the ECIES context the keys were wrapped under; Recipients are
// the per-node rows, matched by key_id (the node's encryption-key
// fingerprint).
type ManifestEnvelope struct {
	Schema     string           `json:"schema"`
	Context    string           `json:"context"`
	Recipients []SealedEnvelope `json:"recipients"`
}

// IsModuleUpdate reports whether this manifest selects the G4
// module-targeted apply path: either Target.Kind is explicitly
// TargetKindModuleUpdate, or Modules is non-empty. Either signal alone is
// sufficient (see TargetKindModuleUpdate doc).
func (m *Manifest) IsModuleUpdate() bool {
	return m.Target.Kind == TargetKindModuleUpdate || len(m.Modules) > 0
}

// IsUIPackage reports whether this manifest delivers the dashboard and
// homepage a node serves (uipackage.go) rather than anything it runs.
func (m *Manifest) IsUIPackage() bool {
	return m.Target.Kind == TargetKindUIBundle
}

// IsFlowPackage reports whether this manifest delivers a signed flow bundle
// (flowpackage.go, stack #3424).
func (m *Manifest) IsFlowPackage() bool {
	return m.Target.Kind == TargetKindFlowBundle
}

// ParseManifest decodes a signed update manifest, retaining the raw bytes so
// the signature can be checked over the canonical form of the original
// document (including fields this struct does not model). A document that
// repeats a key in any object is refused (strictjson.go): the struct would
// merge the copies while the canonical bytes keep only the last.
func ParseManifest(raw []byte) (*Manifest, error) {
	if err := assertStrictJSONDocument(raw); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	manifest.raw = append([]byte(nil), raw...)
	return &manifest, nil
}

// VerifySignature checks the manifest's shape and its signature against roots,
// without the receiving host's target, sequence and expiry checks: what the
// coordinator node checks before it accepts a distribution signature.
func (m *Manifest) VerifySignature(roots TrustedRoots) error {
	if err := m.assertRequiredShape(); err != nil {
		return err
	}
	if err := m.assertAlgorithmAdmitted(roots); err != nil {
		return err
	}
	return m.assertSignature(roots)
}

// CanonicalManifestBytes reproduces the desktop updater's canonical JSON:
// every object key sorted lexically, signing.signature removed, compact
// separators, and no HTML escaping. Manifests are expected to be ASCII; the
// only known divergence from JSON.stringify is Go's escaping of U+2028 and
// U+2029, which must not appear in manifest values.
//
// Only a strict document has a canonical form (strictjson.go): one JSON value,
// no object repeating a key. Decoding into a map would otherwise drop every
// earlier copy of a repeated key from the bytes the signature covers, while
// the struct the caller acts on still read them.
//
// signing.pq_signature, the ML-DSA co-signature of the one-way root rotation
// (legacy_bridge.go), is removed as well: both signatures of a rotation cover
// the same statement. A pure ML-DSA manifest that carries it is refused
// (assertAlgorithmAdmitted), so the omission cannot hide an unsigned field.
func CanonicalManifestBytes(raw []byte) ([]byte, error) {
	return canonicalSignedBytes(raw, "signature", "pq_signature")
}

// canonicalSignedBytes is the canonical form with the named signing fields
// removed.
func canonicalSignedBytes(raw []byte, omit ...string) ([]byte, error) {
	if err := assertStrictJSONDocument(raw); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse update manifest: %w", err)
	}
	if signing, ok := doc["signing"].(map[string]any); ok {
		for _, field := range omit {
			delete(signing, field)
		}
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		return nil, fmt.Errorf("canonicalize update manifest: %w", err)
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func assertHash(value, message string) error {
	if !hashPattern.MatchString(value) {
		return errors.New(message)
	}
	return nil
}

// assertLineage enforces the publisher's recorded ancestry verdict.
//
// Only a manifest that explicitly declares itself a rollback is gated. An
// absent provenance block (every manifest published before 2026-08-09) and a
// descendant/initial verdict pass untouched, so this cannot strand the fleet
// on artifacts that predate the field.
func (m *Manifest) assertLineage(allowRollback bool) error {
	if m.Provenance == nil || m.Provenance.Lineage != LineageRollback {
		return nil
	}
	if allowRollback {
		return nil
	}
	detail := ""
	if m.Provenance.SupersedesCommit != "" {
		detail = fmt.Sprintf(" (source %s is NOT a descendant of %s)",
			m.Provenance.SourceCommit, m.Provenance.SupersedesCommit)
	}
	reason := m.Provenance.RollbackReason
	if reason == "" {
		reason = "no reason recorded"
	}
	return fmt.Errorf(
		"update %s is a declared ROLLBACK%s: %s — installing it would revert code that is already live; "+
			"pass --allow-rollback to accept that deliberately",
		m.UpdateID, detail, reason)
}

func (m *Manifest) assertRequiredShape() error {
	if m.Schema != ManifestSchema {
		return errors.New("unsupported update manifest schema")
	}
	if m.UpdateID == "" {
		return errors.New("missing update id")
	}
	if m.Version == "" {
		return errors.New("missing update version")
	}
	if m.Sequence == nil {
		return errors.New("missing update sequence")
	}
	if m.Channel == "" {
		return errors.New("missing update channel")
	}
	if m.CreatedAt == "" {
		return errors.New("missing update creation time")
	}
	if m.ExpiresAt == "" {
		return errors.New("missing update expiration")
	}
	if m.Target.Platform == "" {
		return errors.New("missing update target platform")
	}
	if m.Target.Arch == "" {
		return errors.New("missing update target arch")
	}
	if m.Target.Kind == "" {
		return errors.New("missing update target kind")
	}
	if err := assertHash(m.Bundle.Hash, "missing update bundle hash"); err != nil {
		return err
	}
	if m.Bundle.Size < 0 {
		return errors.New("missing update bundle size")
	}
	if m.Bundle.Format == "" {
		return errors.New("missing update bundle format")
	}
	if err := assertHash(m.Wasm.Hash, "missing update wasm hash"); err != nil {
		return err
	}
	if m.Signing.KeyID == "" {
		return errors.New("missing update signing key id")
	}
	// ML-DSA-65, or exactly "Ed25519" for the one-way root rotation, which is
	// judged against the active roots (assertAlgorithmAdmitted) before
	// anything else.
	if m.Signing.Algorithm != UpdateSignatureAlgorithm && m.Signing.Algorithm != LegacyBridgeAlgorithm {
		if isClassicalAlgorithm(m.Signing.Algorithm) {
			return fmt.Errorf("update signing algorithm %q: %w", m.Signing.Algorithm, pqcrypto.ErrClassicalRefused)
		}
		return errors.New("unsupported update signing algorithm")
	}
	if m.Signing.Signature == "" {
		return errors.New("missing update signature")
	}
	if err := m.assertModuleTargets(); err != nil {
		return err
	}
	if err := m.assertTrustRoots(); err != nil {
		return err
	}
	if m.IsUIPackage() {
		return m.assertUIPackageShape()
	}
	if m.IsFlowPackage() {
		return m.assertFlowPackageShape()
	}
	return nil
}

// assertModuleTargets validates the optional G4 Modules[] declaration: a
// module-update target kind requires at least one module target, and every
// module target needs a non-empty id, a valid 64-hex sha256 hash, and a path
// that stays inside the bundle root (checked structurally with safeJoin
// against a synthetic root — the real bundle root is only known at apply
// time, where the check is repeated against the real paths).
func (m *Manifest) assertModuleTargets() error {
	if m.Target.Kind == TargetKindModuleUpdate && len(m.Modules) == 0 {
		return errors.New("module-update target requires at least one module target")
	}
	seenPaths := make(map[string]bool, len(m.Modules))
	for i, module := range m.Modules {
		if strings.TrimSpace(module.ID) == "" {
			return fmt.Errorf("missing module target id at index %d", i)
		}
		if err := assertHash(module.Hash, fmt.Sprintf("missing or invalid module target hash for %s", module.ID)); err != nil {
			return err
		}
		if strings.TrimSpace(module.Path) == "" {
			return fmt.Errorf("missing module target path for %s", module.ID)
		}
		if _, err := safeJoin(moduleTargetValidationRoot, module.Path); err != nil {
			return fmt.Errorf("module target %s: %w", module.ID, err)
		}
		normalized := strings.ToLower(filepath.ToSlash(module.Path))
		if seenPaths[normalized] {
			return fmt.Errorf("duplicate module target path: %s", module.Path)
		}
		seenPaths[normalized] = true
	}
	return nil
}

// moduleTargetValidationRoot is a synthetic (never-created) base directory
// used only to run safeJoin's lexical "does this escape the root" check on a
// module target's Path at manifest-validate time, before any real bundle
// root exists on disk.
const moduleTargetValidationRoot = "bundle-root"

func platformMatches(manifestPlatform, hostPlatform string) bool {
	if manifestPlatform == hostPlatform {
		return true
	}
	// The signed-updater design uses Electron-style names; the CLI lane uses
	// Go runtime names. Accept the documented aliases in either direction.
	return (manifestPlatform == "win32" && hostPlatform == "windows") ||
		(manifestPlatform == "windows" && hostPlatform == "win32")
}

func archMatches(manifestArch, hostArch string) bool {
	if manifestArch == hostArch {
		return true
	}
	return (manifestArch == "x64" && hostArch == "amd64") ||
		(manifestArch == "amd64" && hostArch == "x64")
}

func (m *Manifest) assertTarget(platform, arch string) error {
	// UI and flow packages are portable across platforms, so they target "any";
	// nothing else may, because a binary that claims every platform is a
	// binary for none of them.
	if m.IsUIPackage() || m.IsFlowPackage() {
		if m.Target.Platform != TargetAny || m.Target.Arch != TargetAny {
			return fmt.Errorf("a %s package must target platform any and arch any", m.Target.Kind)
		}
		return nil
	}
	if m.Target.Platform == TargetAny || m.Target.Arch == TargetAny {
		return errors.New("only a UI or flow package may target any platform or arch")
	}
	if !platformMatches(m.Target.Platform, platform) {
		return errors.New("update target platform mismatch")
	}
	if !archMatches(m.Target.Arch, arch) {
		return errors.New("update target arch mismatch")
	}
	return nil
}

func (m *Manifest) assertExpiration(now time.Time) error {
	expiresAt, err := time.Parse(time.RFC3339, m.ExpiresAt)
	if err != nil {
		return errors.New("invalid update expiration")
	}
	if !expiresAt.After(now) {
		return errors.New("update manifest expired")
	}
	return nil
}

// assertCompatibility enforces the G3 min_kubo_version gate. When the
// manifest declares no compatibility requirement, or the caller does not
// know the installed Kubo version, the check is skipped (back-compat: older
// callers that never set VerifyOptions.InstalledKuboVersion see no change
// in behavior). The gate only fires when both sides are known and the
// installed version is strictly older than required.
func (m *Manifest) assertCompatibility(installedKuboVersion string) error {
	if m.Compatibility == nil {
		return nil
	}
	minVersion := strings.TrimSpace(m.Compatibility.MinKuboVersion)
	if minVersion == "" {
		return nil
	}
	installed := strings.TrimSpace(installedKuboVersion)
	if installed == "" {
		return nil
	}
	cmp, err := compareVersions(installed, minVersion)
	if err != nil {
		return fmt.Errorf("invalid kubo version for compatibility check: %w", err)
	}
	if cmp < 0 {
		return fmt.Errorf("update requires kubo >= %s, installed %s", minVersion, installed)
	}
	return nil
}

// CompareVersions compares two dot-separated numeric version strings
// (optionally "v"-prefixed, optionally carrying a "-"/"+" pre-release or
// build suffix which is ignored), returning -1, 0, or 1. Missing trailing
// segments are treated as 0 (e.g. "0.29" == "0.29.0").
func CompareVersions(a, b string) (int, error) {
	return compareVersions(a, b)
}

// VersionOlderThan reports whether candidate is strictly older than running
// according to CompareVersions. Empty or unparseable versions return false.
func VersionOlderThan(candidate, running string) bool {
	candidate = strings.TrimSpace(candidate)
	running = strings.TrimSpace(running)
	if candidate == "" || running == "" {
		return false
	}
	cmp, err := compareVersions(candidate, running)
	return err == nil && cmp < 0
}

// SameVersion reports whether a and b name the exact same version string
// (ignoring leading/trailing whitespace and an optional leading "v").
func SameVersion(a, b string) bool {
	a = strings.TrimPrefix(strings.TrimSpace(a), "v")
	b = strings.TrimPrefix(strings.TrimSpace(b), "v")
	return a != "" && a == b
}

// InstalledBundleVersion returns the version declared by the bundle's
// manifest.json at paths.BuildRoot(), or "" if unavailable.
func InstalledBundleVersion(paths Paths) string {
	root := strings.TrimSpace(paths.BuildRoot())
	if root == "" {
		return ""
	}
	version, _, err := readBundleVersionAndChannel(root)
	if err != nil {
		return ""
	}
	return version
}

// compareVersions compares two dot-separated numeric version strings
// (optionally "v"-prefixed, optionally carrying a "-"/"+" pre-release or
// build suffix which is ignored), returning -1, 0, or 1. Missing trailing
// segments are treated as 0 (e.g. "0.29" == "0.29.0").
func compareVersions(a, b string) (int, error) {
	pa, err := parseVersionParts(a)
	if err != nil {
		return 0, err
	}
	pb, err := parseVersionParts(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1, nil
			}
			return 1, nil
		}
	}
	return 0, nil
}

func parseVersionParts(v string) ([]int, error) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	if v == "" {
		return nil, fmt.Errorf("empty version string")
	}
	fields := strings.Split(v, ".")
	parts := make([]int, len(fields))
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("invalid version segment %q in %q", f, v)
		}
		parts[i] = n
	}
	return parts, nil
}

func (m *Manifest) assertSequence(currentSequence int64) error {
	if *m.Sequence > currentSequence {
		return nil
	}
	if m.Rollback == nil || m.Rollback.Reason == "" || m.Rollback.PreviousSequence == nil {
		return errors.New("update sequence rejected")
	}
	if *m.Sequence < *m.Rollback.PreviousSequence {
		return errors.New("update rollback sequence rejected")
	}
	return nil
}

// UpdateSignatureAlgorithm is the one algorithm update manifests and signals
// are signed with since DigitalArsenal/spacedatanetwork-stack#1629: pure
// ML-DSA-65 (FIPS 204, empty context). Ed25519 is refused, with no fallback.
const UpdateSignatureAlgorithm = pqcrypto.AlgMLDSA65

// TrustedRoots maps signing key ids to base64-encoded ML-DSA-65 (or
// ML-DSA-87) public keys: SPKI DER (OpenSSL / Node export form) or the raw
// key. An Ed25519 root verifies nothing.
type TrustedRoots map[string]string

func decodeTrustedPublicKey(encoded string) ([]byte, error) {
	der, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, hexErr := hex.DecodeString(encoded)
		if hexErr != nil {
			return nil, errors.New("invalid trusted update root encoding")
		}
		der = raw
	}
	switch len(der) {
	case ed25519.PublicKeySize:
		return nil, fmt.Errorf("trusted update root is a raw Ed25519 key: %w", pqcrypto.ErrClassicalRefused)
	case pqcrypto.MLDSA65PublicKeySize, pqcrypto.MLDSA87PublicKeySize:
		return der, nil
	}
	pub, _, err := pqcrypto.ParseMLDSASPKI(der)
	if err != nil {
		return nil, fmt.Errorf("parse trusted update root: %w", err)
	}
	return pub, nil
}

// decodeClassicalRoot decodes an Ed25519 root (raw, hex or SPKI) only so the
// SEC-001 denial check can recognise a leaked key; it is never a verifier.
//
// A 64-character hex key is also valid base64 (of 48 bytes), so the hex
// reading is tried whenever the base64 reading is not an Ed25519 key.
func decodeClassicalRoot(encoded string) (ed25519.PublicKey, bool) {
	if der, err := base64.StdEncoding.DecodeString(encoded); err == nil {
		if len(der) == ed25519.PublicKeySize {
			return der, true
		}
		if parsed, err := x509.ParsePKIXPublicKey(der); err == nil {
			if key, ok := parsed.(ed25519.PublicKey); ok {
				return key, true
			}
		}
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, false
	}
	return raw, true
}

func (m *Manifest) assertSignature(roots TrustedRoots) error {
	if m.Signing.Algorithm != UpdateSignatureAlgorithm {
		// Only the one-way Ed25519 -> ML-DSA rotation, only on legacy roots.
		return m.assertBridgeSignature(roots)
	}
	trusted, ok := roots[m.Signing.KeyID]
	if !ok || trusted == "" {
		return errors.New("untrusted update signing key")
	}
	// Whatever handed these roots in (a trust file, the compiled-in set, a
	// caller building them by hand): a SEC-001 key never verifies an update.
	if err := refuseDeniedRoot(m.Signing.KeyID, trusted); err != nil {
		return err
	}
	if m.Signing.PublicKey != "" && m.Signing.PublicKey != trusted {
		return errors.New("update signing key mismatch")
	}
	publicKey, err := decodeTrustedPublicKey(trusted)
	if err != nil {
		return err
	}
	signature, err := base64.StdEncoding.DecodeString(m.Signing.Signature)
	if err != nil {
		return errors.New("invalid update signature encoding")
	}
	canonical, err := CanonicalManifestBytes(m.raw)
	if err != nil {
		return err
	}

	// ONE ACCEPTED FORM since #1629: the signature covers
	// SDN-UPDATE-MANIFEST-V1 || 0x00 || sha256(canonical). The legacy
	// bare-canonical form was only ever signed with Ed25519 and is gone with
	// it. The domain is matched by EQUALITY, not by sigdomain.Registered(): a
	// registry lookup would accept SDN-MODULE-PUBLICATION-V1 here, which is the
	// cross-protocol replay the registry exists to prevent.
	domain := strings.TrimSpace(m.Signing.StatementDomain)
	if domain == "" {
		return errors.New("update manifest names no statement_domain: the legacy bare-canonical form was Ed25519-only and is refused")
	}
	if domain != sigdomain.DomainUpdateManifestV1 {
		return fmt.Errorf("unsupported update signature statement domain %q", domain)
	}
	sum := sha256.Sum256(canonical)
	preimage, err := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if err != nil {
		return fmt.Errorf("build update signature statement: %w", err)
	}

	if _, err := pqcrypto.MLDSAVerify(publicKey, preimage, signature); err != nil {
		return errors.New("invalid update signature")
	}
	return nil
}

type VerifyOptions struct {
	Platform        string
	Arch            string
	CurrentSequence int64
	TrustedRoots    TrustedRoots
	Now             time.Time
	// InstalledKuboVersion is the currently-installed Kubo version, used to
	// enforce a manifest's compatibility.min_kubo_version gate (G3). Left
	// empty, the gate is skipped — existing callers built before this field
	// existed see no behavior change until a coordinator wires the actual
	// installed version in (see node.go TODO in the G3 report).
	InstalledKuboVersion string

	// AllowRollback permits installing a manifest whose provenance declares
	// LineageRollback. It defaults to false everywhere on purpose: going
	// BACKWARDS in source lineage is a legitimate operation and an ordinary
	// mistake, and the two are distinguishable only by whether an operator
	// said so. `update install --allow-rollback` is that statement.
	AllowRollback bool

	// RunningBundleVersion is the bundle version of the build this process
	// runs (RunningIdentity). A UI package verifies only when it names it in
	// compatibility.bundle_versions.
	RunningBundleVersion string
}

type VerifyResult struct {
	UpdateID   string
	Version    string
	Sequence   int64
	Channel    string
	TargetKind string
	BundleHash string
	WasmHash   string
	BundleSize int64
}

// Validate checks the manifest shape, target, expiration, sequence policy,
// expected bundle hash, and signature, mirroring validateUpdateManifest in
// the desktop updater.
func (m *Manifest) Validate(bundleHash string, opts VerifyOptions) (*VerifyResult, error) {
	if err := m.assertRequiredShape(); err != nil {
		return nil, err
	}
	if err := m.assertAlgorithmAdmitted(opts.TrustedRoots); err != nil {
		return nil, err
	}
	if err := m.assertTarget(opts.Platform, opts.Arch); err != nil {
		return nil, err
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if err := m.assertExpiration(now); err != nil {
		return nil, err
	}
	if err := m.assertSequence(opts.CurrentSequence); err != nil {
		return nil, err
	}
	if err := m.assertCompatibility(opts.InstalledKuboVersion); err != nil {
		return nil, err
	}
	if m.IsUIPackage() && !m.ServesOn(opts.RunningBundleVersion) {
		return nil, fmt.Errorf("UI package %s was made for builds %s; this node runs %q",
			m.UpdateID, strings.Join(m.Compatibility.BundleVersions, ", "), opts.RunningBundleVersion)
	}
	if m.IsFlowPackage() && m.Compatibility != nil && len(m.Compatibility.BundleVersions) > 0 && !m.ServesOn(opts.RunningBundleVersion) {
		return nil, fmt.Errorf("flow package %s was made for builds %s; this node runs %q",
			m.UpdateID, strings.Join(m.Compatibility.BundleVersions, ", "), opts.RunningBundleVersion)
	}
	if !m.IsUIPackage() && !m.IsFlowPackage() && !m.IsModuleUpdate() && !opts.AllowRollback && VersionOlderThan(m.Version, opts.RunningBundleVersion) {
		return nil, fmt.Errorf("update %s is version %s, older than the running build %s",
			m.UpdateID, m.Version, opts.RunningBundleVersion)
	}
	if err := m.assertLineage(opts.AllowRollback); err != nil {
		return nil, err
	}
	if m.Bundle.Hash != bundleHash {
		return nil, errors.New("update bundle hash mismatch")
	}
	if err := m.assertSignature(opts.TrustedRoots); err != nil {
		return nil, err
	}
	return &VerifyResult{
		UpdateID:   m.UpdateID,
		Version:    m.Version,
		Sequence:   *m.Sequence,
		Channel:    m.Channel,
		TargetKind: m.Target.Kind,
		BundleHash: m.Bundle.Hash,
		WasmHash:   m.Wasm.Hash,
		BundleSize: m.Bundle.Size,
	}, nil
}

// VerifyPayload validates the manifest against concrete carrier and bundle
// bytes, mirroring verifyDownloadedUpdatePayload in the desktop updater.
func (m *Manifest) VerifyPayload(wasmBytes, bundleBytes []byte, opts VerifyOptions) (*VerifyResult, error) {
	bundleHash := sha256Hex(bundleBytes)
	result, err := m.Validate(bundleHash, opts)
	if err != nil {
		return nil, err
	}
	if m.Wasm.Hash != sha256Hex(wasmBytes) {
		return nil, errors.New("update wasm hash mismatch")
	}
	if m.Bundle.Size != int64(len(bundleBytes)) {
		return nil, errors.New("update bundle size mismatch")
	}
	return result, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
