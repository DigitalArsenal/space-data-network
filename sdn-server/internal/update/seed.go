package update

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// localSignedManifestNames are the paths inside a bundle where a packager or
// installer may place the bundle's own signed org.spacedatanetwork.update.v1
// manifest so first start can seed updates/state.json without a network fetch.
var localSignedManifestNames = []string{
	filepath.Join(updatesDirName, "installed-manifest.json"),
	filepath.Join(trustDirName, "update-manifest.json"),
	"update-manifest.json",
}

// SeedStateOptions names the bundle whose installed sequence is being seeded
// from its own signed update manifest.
type SeedStateOptions struct {
	TrustedRoots   TrustedRoots
	Platform       string
	Arch           string
	Kind           string
	Channel        string
	RunningVersion string
	Now            time.Time
}

// SeedStateFromSignedManifest verifies manifestBytes against opts.TrustedRoots
// and, when it matches the running build and the bundle has no recorded
// sequence yet (sequence == 0), seeds updates/state.json with its signed
// sequence, update_id, version, and channel. It never lowers or replaces a
// positive recorded sequence.
//
// Expiry is intentionally not checked: a bundle installed months ago still
// came from its own validly signed release manifest.
func SeedStateFromSignedManifest(paths Paths, manifestBytes []byte, opts SeedStateOptions) (*State, bool, error) {
	state, err := LoadState(paths)
	if err != nil {
		return nil, false, err
	}
	if state.Sequence > 0 {
		return state, false, nil
	}
	if len(opts.TrustedRoots) == 0 {
		return state, false, errors.New("seed installed state: no trusted update roots")
	}
	running := strings.TrimSpace(opts.RunningVersion)
	if running == "" {
		running = InstalledBundleVersion(paths)
	}
	if running == "" {
		return state, false, errors.New("seed installed state: running bundle version is unknown")
	}
	m, err := ParseManifest(manifestBytes)
	if err != nil {
		return state, false, err
	}
	if err := m.VerifySignature(opts.TrustedRoots); err != nil {
		return state, false, fmt.Errorf("seed installed state: verify signed manifest: %w", err)
	}
	if m.IsUIPackage() || m.IsModuleUpdate() {
		return state, false, fmt.Errorf("seed installed state: manifest %s is not a full bundle", m.UpdateID)
	}
	if err := m.assertTarget(opts.Platform, opts.Arch); err != nil {
		return state, false, fmt.Errorf("seed installed state: %w", err)
	}
	if opts.Kind != "" && m.Target.Kind != opts.Kind {
		return state, false, fmt.Errorf("seed installed state: manifest kind %q != bundle kind %q", m.Target.Kind, opts.Kind)
	}
	if opts.Channel != "" && !strings.EqualFold(m.Channel, opts.Channel) {
		return state, false, fmt.Errorf("seed installed state: manifest channel %q != bundle channel %q", m.Channel, opts.Channel)
	}
	if !SameVersion(m.Version, running) {
		return state, false, fmt.Errorf("seed installed state: manifest version %q != running build %q", m.Version, running)
	}
	if m.Sequence == nil || *m.Sequence <= 0 {
		return state, false, fmt.Errorf("seed installed state: manifest %s has non-positive sequence", m.UpdateID)
	}

	seeded := &State{
		Schema:         StateSchema,
		Sequence:       *m.Sequence,
		UpdateID:       m.UpdateID,
		Version:        m.Version,
		Channel:        m.Channel,
		AppliedAt:      nowOr(opts.Now).UTC().Format(time.RFC3339),
		Previous:       state.Previous,
		Slots:          state.Slots,
		TrustRootsFrom: state.TrustRootsFrom,
	}
	if !paths.IsHome() {
		if err := SaveState(paths, seeded); err != nil {
			return seeded, true, fmt.Errorf("seed installed state: write %s: %w", paths.State, err)
		}
	}
	return seeded, true, nil
}

// SeedStateFromLocalManifest looks for a signed update manifest shipped beside
// the bundle (updates/installed-manifest.json, trust/update-manifest.json, or
// update-manifest.json) and seeds updates/state.json when sequence is 0. If no
// local manifest file exists, it returns (state, false, nil).
func SeedStateFromLocalManifest(paths Paths, opts SeedStateOptions) (*State, bool, error) {
	state, err := LoadState(paths)
	if err != nil {
		return nil, false, err
	}
	if state.Sequence > 0 {
		return state, false, nil
	}
	roots := []string{paths.Root}
	if paths.IsHome() && paths.Installed != "" {
		roots = append(roots, paths.Installed)
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		for _, rel := range localSignedManifestNames {
			candidate := filepath.Join(root, rel)
			raw, readErr := os.ReadFile(candidate)
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			if readErr != nil {
				return state, false, fmt.Errorf("read local signed manifest %s: %w", candidate, readErr)
			}
			return SeedStateFromSignedManifest(paths, raw, opts)
		}
	}
	return state, false, nil
}

// ProviderManifestURL returns the canonical manifest URL on baseURL for a
// specific release version: <baseURL>/<kind>/<channel>/<platform>/<arch>/<version>/manifest.json.
func ProviderManifestURL(baseURL, kind, channel, platform, arch, version string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("SDN update feed base URL must use HTTPS")
	}
	if strings.TrimSpace(kind) == "" {
		kind = "cli-bundle"
	}
	for name, value := range map[string]string{
		"kind":     kind,
		"channel":  channel,
		"platform": platform,
		"arch":     arch,
		"version":  version,
	} {
		v := strings.TrimSpace(value)
		if v == "" || v == "." || v == ".." || strings.ContainsAny(v, `/\`) {
			return "", fmt.Errorf("invalid update manifest %s", name)
		}
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + kind + "/" + channel + "/" + platform + "/" + arch + "/" + version + "/manifest.json"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}
