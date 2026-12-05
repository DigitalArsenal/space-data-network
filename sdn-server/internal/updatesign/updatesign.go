// Package updatesign is the node's CONTENT-BOUND update-manifest signer: it
// takes a manifest DOCUMENT, canonicalizes and hashes it itself, and returns a
// detached ML-DSA-65 signature over a domain-separated statement made with the
// node's own signing key.
//
// SEAL COUNCIL 2026-07-30/31 (graph/tasks/sdn-signed-updater.md — Hephaestus
// ship-time producer, Hermes in-node CONCUR on all three questions put to him:
// the additive verifier form, this sibling package, and the audit convention).
//
// It is the SIBLING of internal/modulesign, deliberately not an extension of
// it. Both packages implement the same three non-optional properties over the
// same bonded key, but they validate different content and must never share a
// route: modulesign refuses anything that is not a wasm module, which is
// correct for a module and wrong for a manifest.
//
// THE THREE NON-OPTIONAL PROPERTIES (Hephaestus), all enforced here:
//
//  1. DOMAIN SEPARATION. The signed preimage is
//     sigdomain.Statement(DomainUpdateManifestV1, sha256(canonical)) — never a
//     bare digest, and never the module domain. A signature minted here can
//     therefore never be stapled into a module publication trailer, nor a
//     module signature presented as an update manifest.
//
//  2. NEVER SIGN A CALLER-SUPPLIED DIGEST. Sign takes the manifest DOCUMENT and
//     derives the canonical bytes and their hash itself. The structural half of
//     that guarantee is the manifest validation below: a 64-character hex
//     digest is not a well-formed org.spacedatanetwork.update.v1 document, so
//     it is not merely "not what we asked for" — it is unsignable. This is the
//     manifest analogue of modulesign's wasm-magic check.
//
//  3. APPEND-ONLY AUDIT LINE PER SIGNATURE, and it is a GATE, not a log: if the
//     audit line cannot be durably appended, the signature is DISCARDED and the
//     call fails.
//
// WHY THE NODE CANONICALIZES RATHER THAN SIGNING THE SUBMITTED BYTES VERBATIM.
// The verifier does not check a signature over the bytes it downloaded; it
// checks one over update.CanonicalManifestBytes of those bytes (sorted keys,
// signing.signature deleted). If this package signed the caller's exact byte
// formatting, any whitespace or key-order difference between producer and
// verifier would silently produce an unverifiable release. Signing the same
// canonical form the verifier computes makes the caller's formatting
// irrelevant by construction, which is the only way producer and verifier
// cannot drift.
//
// WHY THE CALLER SUPPLIES signing.statement_domain AND THE NODE ONLY CHECKS IT.
// The domain label lives INSIDE the signed document (canonicalization removes
// only signing.signature), so it is covered by the signature — that is what
// makes it unforgeable rather than a hint. The node therefore cannot insert it
// after the fact without changing the bytes the caller would have to
// reconstruct. Requiring the caller to state it and refusing anything but the
// one registered value keeps the node from ever returning a document, only a
// signature over the document it was handed.
package updatesign

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sec001"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
	"github.com/spacedatanetwork/sdn-server/internal/update"
)

// SignatureAlgorithm is the value the manifest's signing.algorithm field must
// carry. It matches desktop/src/sdn-updater/manifest.js:103 and
// internal/update/manifest.go:215 exactly — both verifiers refuse any other
// value, so accepting one here would mint a signature nothing can check.
//
// Since DigitalArsenal/spacedatanetwork-stack#1629 it is pure ML-DSA-65
// (FIPS 204, empty context, deterministic), matching
// space-data-module-sdk 0.14.0 signUpdateStatement byte for byte.
const SignatureAlgorithm = "ML-DSA-65"

// MaxManifestBytes caps a single signing request. An update manifest is a few
// kilobytes of JSON; 1 MiB is orders of magnitude above any real one and far
// below anything that could wedge the daemon.
const MaxManifestBytes = 1 << 20

// Refusal is a REFUSED signing request: the input was not something this node
// will put its bonded key behind. Code is a stable machine token appearing in
// both the audit line and the HTTP error envelope; a Refusal is always the
// caller's fault and always maps to 4xx.
type Refusal struct {
	Code    string
	Message string
}

func (e *Refusal) Error() string { return e.Code + ": " + e.Message }

func refuse(code, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Refusal codes.
const (
	CodeEmptyPayload      = "EMPTY_PAYLOAD"
	CodePayloadTooLarge   = "PAYLOAD_TOO_LARGE"
	CodeNotAManifest      = "NOT_AN_UPDATE_MANIFEST"
	CodeBadStatementScope = "STATEMENT_DOMAIN_INVALID"
	// CodeDigestNotAccepted is raised by the transport layer, and is declared
	// here so the code vocabulary lives in one place.
	CodeDigestNotAccepted = "DIGEST_NOT_ACCEPTED"
)

var hexHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Result is one issued signature.
type Result struct {
	ContentHash     string // lowercase hex SHA-256 of the CANONICAL manifest bytes
	StatementDomain string // the registered domain bound into the preimage
	SignatureB64    string // detached ML-DSA-65 signature (3309 B), standard base64 — the form
	SignatureHex    string // the same signature as lowercase hex, for the audit/log lane
	PublicKeyB64    string // node signing public key, SPKI DER base64 (trust-store form)
	PublicKeyHex    string // node signing public key, raw lowercase hex
	Algorithm       string // "ML-DSA-65" ("Ed25519" only from a legacy bridge signer)

	// The ML-DSA proof-of-possession co-signature of a Hop 2 root rotation
	// (SignerOptions.CoSignMLDSA): signing.pq_signature / pq_key_id /
	// pq_algorithm. Empty otherwise.
	PQSignatureB64 string
	PQKeyID        string
	PQAlgorithm    string
	CanonicalBytes int       // size of the canonical document that was hashed
	Resigned       bool      // the submitted document already carried a signature
	SignedAt       time.Time // UTC

	// Release identity, echoed back so a caller can log what it just shipped
	// without re-parsing its own submission.
	UpdateID string
	Version  string
	Sequence int64
	Channel  string
	Target   string
}

// Signer holds the node's signing key. Construct one per node; it is safe for
// concurrent use.
type Signer struct {
	seed  []byte // 32-byte ML-DSA-65 seed
	pub   []byte // 1952-byte ML-DSA-65 public key
	audit *AuditLog
	now   func() time.Time

	// legacy is set ONLY by SignerOptions.AllowLegacyEd25519Bridge: the
	// Ed25519 release root of the v1.1.x fleet, used for the one-way
	// migration and nothing else (internal/update/legacy_bridge.go).
	legacy ed25519.PrivateKey
	// cosignSeed/cosignPub: the ML-DSA-65 key that co-signs a Hop 2 rotation.
	cosignSeed []byte
	cosignPub  []byte
}

// SignerOptions selects the explicit, never-default legacy bridge.
//
// The default (the zero value, and NewSigner) is pure ML-DSA-65: a 64-byte
// Ed25519 key is refused as classical. The bridge exists for ONE purpose, the
// owner's 2026-12-05 ruling that the post-quantum cutover lands on every
// running v1.1.x node through the update channel, without a reinstall:
//
//   - Hop 1, AllowLegacyEd25519Bridge alone: the manifest is signed with the
//     fleet's Ed25519 root and must carry NO trust_roots and no pq_* fields,
//     so an unmodified v1.1.x node verifies and installs the PQ binary.
//   - Hop 2, AllowLegacyEd25519Bridge + CoSignMLDSA: the manifest must carry
//     trust_roots naming only ML-DSA-65/87 keys, among them the co-signing
//     key; it is signed with the Ed25519 root AND co-signed (pq_signature)
//     with the ML-DSA key over the same statement. A PQ node on legacy roots
//     installs it and is ML-DSA-rooted from then on.
type SignerOptions struct {
	AllowLegacyEd25519Bridge bool
	// CoSignMLDSA is the 32-byte ML-DSA-65 seed of one of the new roots.
	CoSignMLDSA []byte
}

// NewSigner wraps the node's 32-byte ML-DSA-65 publication seed
// (Node.PublicationSeed()). A 64-byte Ed25519 key is refused as classical.
//
// audit is REQUIRED: a signer that cannot audit must not exist, so a nil audit
// log is a construction error rather than a silently unaudited signer.
func NewSigner(rawKey []byte, audit *AuditLog) (*Signer, error) {
	return NewSignerWithOptions(rawKey, audit, SignerOptions{})
}

// NewSignerWithOptions is NewSigner with the explicit legacy bridge (see
// SignerOptions). With AllowLegacyEd25519Bridge the key must be the 64-byte
// Ed25519 private key of a legacy root (never a SEC-001 key).
func NewSignerWithOptions(rawKey []byte, audit *AuditLog, opts SignerOptions) (*Signer, error) {
	if opts.AllowLegacyEd25519Bridge {
		return newLegacyBridgeSigner(rawKey, audit, opts.CoSignMLDSA)
	}
	if len(opts.CoSignMLDSA) != 0 {
		return nil, errors.New("an ML-DSA co-signature is only for the legacy Ed25519 bridge (AllowLegacyEd25519Bridge)")
	}
	if len(rawKey) != pqcrypto.MLDSASeedSize {
		if len(rawKey) == 64 {
			return nil, fmt.Errorf("update manifest signer was handed a 64-byte Ed25519 key: %w", pqcrypto.ErrClassicalRefused)
		}
		return nil, fmt.Errorf("update manifest signer requires a %d-byte ML-DSA-65 seed, got %d", pqcrypto.MLDSASeedSize, len(rawKey))
	}
	if audit == nil {
		return nil, fmt.Errorf("update manifest signer requires an audit log: an unauditable signature over the node publisher key is not permitted")
	}
	pub, err := pqcrypto.MLDSA65PublicKey(rawKey)
	if err != nil {
		return nil, err
	}
	return &Signer{
		seed:  append([]byte(nil), rawKey...),
		pub:   pub,
		audit: audit,
		now:   func() time.Time { return time.Now().UTC() },
	}, nil
}

func newLegacyBridgeSigner(rawKey []byte, audit *AuditLog, cosign []byte) (*Signer, error) {
	if len(rawKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("the legacy Ed25519 bridge signer requires the %d-byte Ed25519 private key of a legacy update root, got %d bytes", ed25519.PrivateKeySize, len(rawKey))
	}
	if audit == nil {
		return nil, fmt.Errorf("update manifest signer requires an audit log: an unauditable signature over the node publisher key is not permitted")
	}
	key := ed25519.PrivateKey(append([]byte(nil), rawKey...))
	pub := key.Public().(ed25519.PublicKey)
	if !ed25519.PrivateKey(rawKey).Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, errors.New("the legacy Ed25519 bridge key is malformed")
	}
	if sec001.DeniedEd25519(pub) {
		return nil, errors.New("the legacy Ed25519 bridge key is a SEC-001 leaked key and can never sign an update")
	}
	signer := &Signer{
		pub:    append([]byte(nil), pub...),
		audit:  audit,
		now:    func() time.Time { return time.Now().UTC() },
		legacy: key,
	}
	if len(cosign) != 0 {
		if len(cosign) != pqcrypto.MLDSASeedSize {
			return nil, fmt.Errorf("the ML-DSA co-signing key must be a %d-byte ML-DSA-65 seed, got %d bytes", pqcrypto.MLDSASeedSize, len(cosign))
		}
		cosignPub, err := pqcrypto.MLDSA65PublicKey(cosign)
		if err != nil {
			return nil, err
		}
		signer.cosignSeed = append([]byte(nil), cosign...)
		signer.cosignPub = cosignPub
	}
	return signer, nil
}

// LegacyBridge reports whether this signer is the explicit Ed25519 bridge.
func (s *Signer) LegacyBridge() bool { return s.legacy != nil }

// CoSignKeyID is the key id of the ML-DSA co-signing key, or "".
func (s *Signer) CoSignKeyID() string {
	if s.cosignPub == nil {
		return ""
	}
	return update.RootKeyID(s.cosignPub)
}

// algorithm is the signing.algorithm this signer issues.
func (s *Signer) algorithm() string {
	if s.legacy != nil {
		return update.LegacyBridgeAlgorithm
	}
	return SignatureAlgorithm
}

// sign signs statement with this signer's key.
func (s *Signer) sign(statement []byte) ([]byte, error) {
	if s.legacy != nil {
		return ed25519.Sign(s.legacy, statement), nil
	}
	return pqcrypto.MLDSA65Sign(s.seed, statement)
}

// PublicKeyHex is the node's advertised publisher key, raw lowercase hex — the
// same value internal/node/module_signature_policy.go self-trusts.
func (s *Signer) PublicKeyHex() string { return hex.EncodeToString(s.pub) }

// PublicKeyB64 is the SPKI DER form the update trust store holds
// (internal/update/manifest.go decodeTrustedPublicKey accepts both, but the
// desktop verifier's publicKeyFromBase64 accepts ONLY SPKI DER, so this is the
// form an operator must install).
func (s *Signer) PublicKeyB64() string {
	if s.legacy != nil {
		der, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(s.pub))
		if err != nil {
			return ""
		}
		return base64.StdEncoding.EncodeToString(der)
	}
	return spkiBase64(s.pub)
}

// KeyID is the node key's fingerprint in the house convention: sha256 of the
// raw public key, truncated to PrincipalFingerprintLen hex characters. It is
// the value a manifest's signing.key_id and the trust store's key must both
// carry, so an operator installing a trust root and a producer minting a
// manifest cannot disagree about the label.
func (s *Signer) KeyID() string {
	sum := sha256.Sum256(s.pub)
	return hex.EncodeToString(sum[:])[:PrincipalFingerprintLen]
}

// Request is one signing call. Requester and RemoteIP are recorded in the audit
// line only; neither influences what is signed.
//
// Requester MUST already be a non-reversible fingerprint of the calling
// principal, never a raw xpub — see internal/api/update_signing.go, which
// derives it.
type Request struct {
	Manifest  []byte
	Requester string
	RemoteIP  string
}

// Sign canonicalizes and hashes req.Manifest, signs the domain-separated
// statement, appends the audit line, and only then returns the signature.
//
// Every exit — refusal, internal error, or success — writes exactly one audit
// line. On audit-append failure the computed signature is discarded and an
// error is returned: property 3 is a gate.
func (s *Signer) Sign(req Request) (*Result, error) {
	at := s.now()

	facts, canonical, refusal := s.validate(req.Manifest)
	if refusal != nil {
		_ = s.audit.Append(Entry{
			Timestamp:       at,
			Event:           EventRefused,
			StatementDomain: sigdomain.DomainUpdateManifestV1,
			SignerPubKeyHex: s.PublicKeyHex(),
			SubmittedBytes:  len(req.Manifest),
			Requester:       req.Requester,
			RemoteIP:        req.RemoteIP,
			Reason:          refusal.Code,
			Detail:          refusal.Message,
		})
		return nil, refusal
	}

	sum := sha256.Sum256(canonical)
	contentHash := hex.EncodeToString(sum[:])

	statement, err := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if err != nil {
		// Unreachable with a registered domain and a 32-byte hash; treated as
		// an internal fault, still audited.
		_ = s.audit.Append(Entry{
			Timestamp:       at,
			Event:           EventFailed,
			ContentHash:     contentHash,
			StatementDomain: sigdomain.DomainUpdateManifestV1,
			SignerPubKeyHex: s.PublicKeyHex(),
			SubmittedBytes:  len(req.Manifest),
			CanonicalBytes:  len(canonical),
			Requester:       req.Requester,
			RemoteIP:        req.RemoteIP,
			Reason:          "STATEMENT_BUILD_FAILED",
			Detail:          err.Error(),
		})
		return nil, fmt.Errorf("build signing statement: %w", err)
	}

	signature, err := s.sign(statement)
	if err != nil {
		return nil, fmt.Errorf("sign update statement: %w", err)
	}
	var pqSignature []byte
	detail := ""
	if s.cosignSeed != nil {
		pqSignature, err = pqcrypto.MLDSA65Sign(s.cosignSeed, statement)
		if err != nil {
			return nil, fmt.Errorf("co-sign update statement: %w", err)
		}
		detail = "legacy Ed25519 bridge, Hop 2: ML-DSA-65 co-signature by " + s.CoSignKeyID() + " pq_signature_hex=" + hex.EncodeToString(pqSignature)
	} else if s.legacy != nil {
		detail = "legacy Ed25519 bridge, Hop 1: no trust_roots"
	}

	// Audit BEFORE the signature leaves this function. If this append fails the
	// signature never reaches the caller, so there is no such thing as an
	// issued-but-unrecorded release signature.
	if auditErr := s.audit.Append(Entry{
		Timestamp:       at,
		Event:           EventIssued,
		ContentHash:     contentHash,
		StatementDomain: sigdomain.DomainUpdateManifestV1,
		SignerPubKeyHex: s.PublicKeyHex(),
		SignatureHex:    hex.EncodeToString(signature),
		SubmittedBytes:  len(req.Manifest),
		CanonicalBytes:  len(canonical),
		UpdateID:        facts.UpdateID,
		Version:         facts.Version,
		Sequence:        facts.Sequence,
		Channel:         facts.Channel,
		Target:          facts.Target,
		Resigned:        facts.Resigned,
		Requester:       req.Requester,
		RemoteIP:        req.RemoteIP,
		Reason:          "ok",
		Detail:          detail,
	}); auditErr != nil {
		return nil, fmt.Errorf("update manifest signature discarded: audit line could not be appended: %w", auditErr)
	}
	pqResult := Result{}
	if pqSignature != nil {
		pqResult = Result{PQSignatureB64: stdBase64(pqSignature), PQKeyID: s.CoSignKeyID(), PQAlgorithm: pqcrypto.AlgMLDSA65}
	}

	return &Result{
		ContentHash:     contentHash,
		StatementDomain: sigdomain.DomainUpdateManifestV1,
		SignatureB64:    stdBase64(signature),
		SignatureHex:    hex.EncodeToString(signature),
		PublicKeyB64:    s.PublicKeyB64(),
		PublicKeyHex:    s.PublicKeyHex(),
		Algorithm:       s.algorithm(),
		PQSignatureB64:  pqResult.PQSignatureB64,
		PQKeyID:         pqResult.PQKeyID,
		PQAlgorithm:     pqResult.PQAlgorithm,
		CanonicalBytes:  len(canonical),
		Resigned:        facts.Resigned,
		SignedAt:        at,
		UpdateID:        facts.UpdateID,
		Version:         facts.Version,
		Sequence:        facts.Sequence,
		Channel:         facts.Channel,
		Target:          facts.Target,
	}, nil
}

// manifestFacts is what the audit line and the response echo back.
type manifestFacts struct {
	UpdateID string
	Version  string
	Sequence int64
	Channel  string
	Target   string
	Resigned bool
}

// submitted is the subset of the manifest this package must understand to
// decide whether it is signable. It deliberately does NOT model the whole
// document: canonicalization covers every field, modelled or not, so unknown
// fields are signed like any other — the same additive property
// internal/update/manifest.go:103-110 already relies on.
type submitted struct {
	Schema   string `json:"schema"`
	UpdateID string `json:"update_id"`
	Version  string `json:"version"`
	Sequence *int64 `json:"sequence"`
	Channel  string `json:"channel"`

	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`

	Target struct {
		Platform string `json:"platform"`
		Arch     string `json:"arch"`
		Kind     string `json:"kind"`
	} `json:"target"`

	Bundle struct {
		Hash   string `json:"hash"`
		Size   *int64 `json:"size"`
		Format string `json:"format"`
	} `json:"bundle"`

	Wasm struct {
		Hash string `json:"hash"`
	} `json:"wasm"`

	Signing struct {
		KeyID           string `json:"key_id"`
		Algorithm       string `json:"algorithm"`
		StatementDomain string `json:"statement_domain"`
		Signature       string `json:"signature"`
		PQKeyID         string `json:"pq_key_id"`
		PQAlgorithm     string `json:"pq_algorithm"`
		PQSignature     string `json:"pq_signature"`
	} `json:"signing"`

	TrustRoots map[string]string `json:"trust_roots"`
}

// validate is the structural half of "never sign a caller-supplied digest".
// It answers exactly one question: is this a well-formed, unambiguous
// org.spacedatanetwork.update.v1 manifest that names this node's reserved
// statement domain? Anything else is refused before a hash is ever computed.
func (s *Signer) validate(body []byte) (manifestFacts, []byte, *Refusal) {
	var facts manifestFacts

	switch {
	case len(body) == 0:
		return facts, nil, refuse(CodeEmptyPayload, "request body is empty; POST the update manifest document")
	case len(body) > MaxManifestBytes:
		return facts, nil, refuse(CodePayloadTooLarge, "manifest is %d bytes, limit is %d", len(body), MaxManifestBytes)
	}

	var doc submitted
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return facts, nil, refuse(CodeNotAManifest,
			"body is not a JSON object: this endpoint signs an update MANIFEST DOCUMENT, never a digest (%v)", err)
	}

	if doc.Schema != update.ManifestSchema {
		return facts, nil, refuse(CodeNotAManifest,
			"schema is %q, want %q: this endpoint signs an update MANIFEST DOCUMENT, never a digest", doc.Schema, update.ManifestSchema)
	}

	// Every field a verifier requires must be present and well-formed BEFORE a
	// signature exists. Signing a manifest that no verifier can accept would
	// spend the bonded key on an artifact that can only ever fail closed.
	for _, check := range []struct {
		value string
		name  string
	}{
		{doc.UpdateID, "update_id"},
		{doc.Version, "version"},
		{doc.Channel, "channel"},
		{doc.CreatedAt, "created_at"},
		{doc.ExpiresAt, "expires_at"},
		{doc.Target.Platform, "target.platform"},
		{doc.Target.Arch, "target.arch"},
		{doc.Target.Kind, "target.kind"},
		{doc.Bundle.Format, "bundle.format"},
		{doc.Signing.KeyID, "signing.key_id"},
	} {
		if strings.TrimSpace(check.value) == "" {
			return facts, nil, refuse(CodeNotAManifest, "manifest is missing %s", check.name)
		}
	}
	if doc.Sequence == nil {
		return facts, nil, refuse(CodeNotAManifest, "manifest is missing an integer sequence")
	}
	if doc.Bundle.Size == nil || *doc.Bundle.Size < 0 {
		return facts, nil, refuse(CodeNotAManifest, "manifest is missing a non-negative bundle.size")
	}
	if !hexHash.MatchString(doc.Bundle.Hash) {
		return facts, nil, refuse(CodeNotAManifest, "bundle.hash is not a lowercase hex sha-256")
	}
	if !hexHash.MatchString(doc.Wasm.Hash) {
		return facts, nil, refuse(CodeNotAManifest, "wasm.hash is not a lowercase hex sha-256")
	}
	if doc.Signing.Algorithm != s.algorithm() {
		return facts, nil, refuse(CodeNotAManifest,
			"signing.algorithm is %q, want %q — both verifiers refuse anything else", doc.Signing.Algorithm, s.algorithm())
	}
	if refusal := s.validateBridge(&doc); refusal != nil {
		return facts, nil, refusal
	}

	// The domain must be stated by the caller and must be EXACTLY the reserved
	// one. Note the deliberate asymmetry with sigdomain.Registered(): this is
	// an equality check against a single constant, not a registry lookup, so
	// this endpoint can never be talked into signing a module-publication
	// statement by naming that domain in a manifest.
	if doc.Signing.StatementDomain != sigdomain.DomainUpdateManifestV1 {
		if strings.TrimSpace(doc.Signing.StatementDomain) == "" {
			return facts, nil, refuse(CodeBadStatementScope,
				"manifest is missing signing.statement_domain: set it to %q before submitting, so the domain is covered by the signature it authorizes",
				sigdomain.DomainUpdateManifestV1)
		}
		return facts, nil, refuse(CodeBadStatementScope,
			"signing.statement_domain is %q; this endpoint signs %q only",
			doc.Signing.StatementDomain, sigdomain.DomainUpdateManifestV1)
	}

	canonical, err := update.CanonicalManifestBytes(body)
	if err != nil {
		return facts, nil, refuse(CodeNotAManifest, "manifest could not be canonicalized: %v", err)
	}

	facts = manifestFacts{
		UpdateID: doc.UpdateID,
		Version:  doc.Version,
		Sequence: *doc.Sequence,
		Channel:  doc.Channel,
		Target:   doc.Target.Kind + "/" + doc.Target.Platform + "/" + doc.Target.Arch,
		Resigned: strings.TrimSpace(doc.Signing.Signature) != "",
	}
	return facts, canonical, nil
}

// CodeBridgeRefused marks a manifest the legacy bridge will not sign (or a
// bridge-only field submitted to the default signer).
const CodeBridgeRefused = "LEGACY_BRIDGE_REFUSED"

// validateBridge enforces the ratchet's signing rules: the default signer
// signs no pq_* fields; Hop 1 carries no trust_roots and no pq_* fields; Hop 2
// carries ML-DSA-65/87 trust_roots only, among them the co-signing key, and
// names that key as pq_key_id / ML-DSA-65 as pq_algorithm.
func (s *Signer) validateBridge(doc *submitted) *Refusal {
	pqFields := doc.Signing.PQKeyID != "" || doc.Signing.PQAlgorithm != "" || doc.Signing.PQSignature != ""
	switch {
	case s.legacy == nil:
		if pqFields {
			return refuse(CodeBridgeRefused, "signing.pq_* belongs only to the legacy Ed25519 bridge's Hop 2 root rotation")
		}
		return nil
	case s.cosignSeed == nil:
		if doc.TrustRoots != nil {
			return refuse(CodeBridgeRefused, "legacy Ed25519 bridge Hop 1 carries no trust_roots: replacing the roots needs an ML-DSA co-signing key (Hop 2)")
		}
		if pqFields {
			return refuse(CodeBridgeRefused, "legacy Ed25519 bridge Hop 1 carries no signing.pq_* fields")
		}
		return nil
	}
	if len(doc.TrustRoots) == 0 {
		return refuse(CodeBridgeRefused, "legacy Ed25519 bridge Hop 2 must carry trust_roots naming the ML-DSA-65/87 roots")
	}
	for id, encoded := range doc.TrustRoots {
		key, err := update.DecodeTrustedRootKey(encoded)
		if err != nil {
			return refuse(CodeBridgeRefused, "trust_roots %s is not an ML-DSA-65/87 key: %v", id, err)
		}
		if update.RootKeyID(key) != id {
			return refuse(CodeBridgeRefused, "trust_roots %s is listed under the wrong key id (its key id is %s)", id, update.RootKeyID(key))
		}
	}
	cosignID := s.CoSignKeyID()
	encoded, ok := doc.TrustRoots[cosignID]
	if !ok {
		return refuse(CodeBridgeRefused, "the ML-DSA co-signing key %s is not one of the manifest's trust_roots", cosignID)
	}
	if key, err := update.DecodeTrustedRootKey(encoded); err != nil || string(key) != string(s.cosignPub) {
		return refuse(CodeBridgeRefused, "trust_roots %s does not hold the co-signing key", cosignID)
	}
	if doc.Signing.PQKeyID != cosignID || doc.Signing.PQAlgorithm != pqcrypto.AlgMLDSA65 {
		return refuse(CodeBridgeRefused, "set signing.pq_key_id=%q and signing.pq_algorithm=%q before signing, so both signatures cover them", cosignID, pqcrypto.AlgMLDSA65)
	}
	return nil
}
