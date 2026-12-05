package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// FeedSignalFile binds a stored signal to the index entry that announces it.
type FeedSignalFile struct {
	Path        string
	Entry       ProviderFeedUpdate
	FeedBaseURL string
}

func ReadTrustRootsFile(path string) (TrustedRoots, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseTrustRoots(raw, "update trust roots")
}

func feedComponent(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`) && filepath.Base(s) == s
}

// FeedSignalFiles reads indexes without following directory symlinks.
func FeedSignalFiles(dir, channel, version string) ([]FeedSignalFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []FeedSignalFile
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "index.json" {
			return nil
		}
		raw, err := root.ReadFile(path)
		if err != nil {
			return err
		}
		feed, err := ParseProviderFeed(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		base, err := ParseFeedBase(feed.FeedBaseURL)
		if err != nil {
			return err
		}
		for _, entry := range feed.Updates {
			if channel != "" && entry.Channel != channel || version != "" && entry.Version != version {
				continue
			}
			for _, c := range []string{entry.Target.Kind, entry.Channel, entry.Target.Platform, entry.Target.Arch, entry.Version} {
				if !feedComponent(c) {
					return fmt.Errorf("invalid feed path component %q", c)
				}
			}
			expected := filepath.Join(entry.Target.Kind, entry.Channel, entry.Target.Platform, entry.Target.Arch)
			if filepath.ToSlash(expected) != filepath.ToSlash(filepath.Dir(path)) {
				return fmt.Errorf("index target disagrees with path %s", path)
			}
			if err := entry.AssertUnderFeed(base); err != nil {
				return err
			}
			files = append(files, FeedSignalFile{Path: filepath.Join(expected, entry.Version, "signal.json"), Entry: entry, FeedBaseURL: feed.FeedBaseURL})
		}
		return nil
	})
	return files, err
}

// MatchFeedSignal compares every modeled field except the signature, the
// timestamps and the rollout window, which the signer sets and the index does
// not carry.
func MatchFeedSignal(signal *Signal, file FeedSignalFile) error {
	expected := SignalFromFeedEntry(file.Entry, file.FeedBaseURL, time.Now(), false)
	actual := *signal
	actual.raw = nil
	actual.RolloutWindowSeconds = nil
	actual.Signing, expected.Signing = SignalSigning{}, SignalSigning{}
	actual.PublishedAt, expected.PublishedAt = "", ""
	actual.ExpiresAt, expected.ExpiresAt = "", ""
	if !reflect.DeepEqual(&actual, expected) {
		return errors.New("signed signal disagrees with the served index entry")
	}
	return nil
}

func VerifyFeedSignal(raw []byte, roots TrustedRoots, file FeedSignalFile) (*Signal, error) {
	signal, err := ParseSignal(raw)
	if err != nil {
		return nil, err
	}
	if err := signal.Verify(SignalVerifyOptions{TrustedRoots: roots, FeedBaseURL: file.FeedBaseURL}); err != nil {
		return nil, err
	}
	if err := MatchFeedSignal(signal, file); err != nil {
		return nil, err
	}
	return signal, nil
}

// ParseSigningKeyPEM reads an ML-DSA-65 PKCS #8 PEM private key (RFC 9881,
// seed-only or seed+expanded, as `openssl genpkey -algorithm ML-DSA-65`
// writes) and returns its 32-byte seed. An Ed25519 key is refused as
// classical (#1629).
func ParseSigningKeyPEM(raw []byte) ([]byte, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("signing key must be a PKCS8 PEM private key")
	}
	seed, err := pqcrypto.ParseMLDSA65PKCS8Seed(block.Bytes)
	if err != nil {
		if errors.Is(err, pqcrypto.ErrClassicalRefused) {
			return nil, fmt.Errorf("signal signing requires ML-DSA-65: %w", err)
		}
		return nil, fmt.Errorf("invalid ML-DSA-65 PKCS8 signing key: %w", err)
	}
	return seed, nil
}

// ParseLegacyEd25519SigningKeyPEM reads the PKCS #8 PEM Ed25519 private key of
// a legacy update root, for the explicit legacy bridge only.
func ParseLegacyEd25519SigningKeyPEM(raw []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("legacy bridge signing key must be a PKCS8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid PKCS8 legacy bridge signing key: %w", err)
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("the legacy bridge signing key must be the Ed25519 key of a legacy update root")
	}
	return key, nil
}

// VerifyFeedSignalDir verifies the signal of every entry of a feed against the
// update roots and returns the signal paths.
func VerifyFeedSignalDir(dir string, roots TrustedRoots) ([]string, error) {
	files, err := FeedSignalFiles(dir, "", "")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("feed contains no entries")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	paths := make([]string, 0, len(files))
	for _, file := range files {
		raw, err := root.ReadFile(file.Path)
		if err != nil {
			return nil, err
		}
		if _, err := VerifyFeedSignal(raw, roots, file); err != nil {
			return nil, fmt.Errorf("%s: %w", file.Path, err)
		}
		paths = append(paths, file.Path)
	}
	return paths, nil
}

// SignFeedSignals uses the receiver's statement and verifier for each index
// entry. A non-nil rolloutWindow is signed into every signal as
// rollout_window_seconds.
func SignFeedSignals(dir string, seed []byte, roots TrustedRoots, rolloutWindow *int64) error {
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		return err
	}
	id := RootKeyID(pub)
	trusted, ok := roots[id]
	if !ok {
		return errors.New("signal signing key is not an update root")
	}
	decoded, err := decodeTrustedPublicKey(trusted)
	if err != nil || !bytes.Equal(pub, decoded) {
		return errors.New("signal signing key does not match its update root")
	}
	spki, err := pqcrypto.MarshalMLDSASPKI(pub)
	if err != nil {
		return err
	}
	return signFeedSignals(dir, roots, rolloutWindow, id, base64.StdEncoding.EncodeToString(spki), SignalSignatureAlgorithm,
		func(statement []byte) ([]byte, error) { return pqcrypto.MLDSA65Sign(seed, statement) })
}

// SignFeedSignalsLegacyEd25519Bridge is SignFeedSignals for the explicit
// legacy bridge (legacy_bridge.go): every signal is signed with the Ed25519
// key of a legacy root, so unmodified v1.1.x nodes (Hop 1) and PQ nodes still
// on legacy roots (Hop 2) fetch the manifest it points at. roots must be the
// legacy Ed25519 set that holds the key; a PQ-rooted set refuses it.
func SignFeedSignalsLegacyEd25519Bridge(dir string, key ed25519.PrivateKey, roots TrustedRoots, rolloutWindow *int64) error {
	if len(key) != ed25519.PrivateKeySize {
		return errors.New("legacy bridge signal key must be an Ed25519 private key")
	}
	if !roots.LegacyEd25519Only() {
		return errClassicalOnPQRoots("legacy bridge signal")
	}
	pub := key.Public().(ed25519.PublicKey)
	id := RootKeyID(pub)
	trusted, ok := roots[id]
	if !ok {
		return errors.New("legacy bridge signal key is not one of the legacy update roots")
	}
	if decoded, ok := decodeClassicalRoot(trusted); !ok || !bytes.Equal(decoded, pub) {
		return errors.New("legacy bridge signal key does not match its update root")
	}
	return signFeedSignals(dir, roots, rolloutWindow, id, trusted, LegacyBridgeAlgorithm,
		func(statement []byte) ([]byte, error) { return ed25519.Sign(key, statement), nil })
}

func signFeedSignals(dir string, roots TrustedRoots, rolloutWindow *int64, id, publicKey, algorithm string, sign func([]byte) ([]byte, error)) error {
	if rolloutWindow != nil && (*rolloutWindow < 0 || *rolloutWindow > MaxRolloutWindowSeconds) {
		return fmt.Errorf("rollout window %d is outside 0..%d seconds", *rolloutWindow, MaxRolloutWindowSeconds)
	}
	files, err := FeedSignalFiles(dir, "", "")
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("feed contains no entries")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	now := time.Now().UTC()
	for _, file := range files {
		signal := SignalFromFeedEntry(file.Entry, file.FeedBaseURL, now, false)
		signal.ExpiresAt = now.Add(SignalMaxTTL).Format(time.RFC3339)
		signal.RolloutWindowSeconds = rolloutWindow
		signal.Signing.KeyID, signal.Signing.PublicKey, signal.Signing.Algorithm = id, publicKey, algorithm
		unsigned, err := signal.Marshal()
		if err != nil {
			return err
		}
		statement, err := SignalStatement(unsigned)
		if err != nil {
			return err
		}
		sig, err := sign(statement)
		if err != nil {
			return err
		}
		signal.Signing.Signature = base64.StdEncoding.EncodeToString(sig)
		raw, err := json.Marshal(signal)
		if err != nil {
			return err
		}
		if _, err := VerifyFeedSignal(raw, roots, file); err != nil {
			return err
		}
		if err := root.WriteFile(file.Path, raw, 0o644); err != nil {
			return err
		}
		written, err := root.ReadFile(file.Path)
		if err != nil {
			return err
		}
		if _, err := VerifyFeedSignal(written, roots, file); err != nil {
			return err
		}
	}
	return nil
}
