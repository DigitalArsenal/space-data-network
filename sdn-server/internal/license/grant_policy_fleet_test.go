package license

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// liveCatalogModuleIDs is the catalog audited on host-01 on 2026-08-07 — the
// only box in the fleet carrying one. All 43 entries had allowed_xpubs=0, so
// all 43 were unrestricted. The deployed policy file must rule on every one of
// them deliberately; a module that falls through to the fail-closed default is
// a module that stops being served, and this test is what catches that before
// a roll rather than after.
var liveCatalogModuleIDs = []string{
	"com.digitalarsenal.examples.remote-sdn-live-e2e",
	"com.digitalarsenal.flows.data-retrieval",
	"com.orbpro.access",
	"com.orbpro.analysis.orbit-determination",
	"com.orbpro.fastest-path",
	"com.orbpro.ffm",
	"com.orbpro.maneuver",
	"com.orbpro.rf-antenna-pattern",
	"com.orbpro.rf-atmospheric-gaseous",
	"com.orbpro.rf-ber-modulation",
	"com.orbpro.rf-cloud-fog",
	"com.orbpro.rf-diffraction",
	"com.orbpro.rf-doppler-fresnel",
	"com.orbpro.rf-empirical",
	"com.orbpro.rf-fspl",
	"com.orbpro.rf-link-budget",
	"com.orbpro.rf-longley-rice",
	"com.orbpro.rf-rain",
	"com.orbpro.sensor-shaders",
	"com.orbpro.sensor-shaders.glsl-bundle",
	"com.orbpro.sgp4",
	"com.orbpro.viewshed-shader",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-0",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-1",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-2",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-3",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-4",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-5",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-6",
	"com.orbpro.viewshed-shader.frustum-fragment.fragment-7",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-0",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-1",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-2",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-3",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-4",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-5",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-6",
	"com.orbpro.viewshed-shader.frustum-vertex.fragment-7",
	"com.orbpro.viewshed-shader.uniforms",
	"com.orbpro.wasm-engine",
	"com.spaceaware.test.add-two",
	"licensing",
	"org.spacedata.analysis.conjunction.assessment",
}

// loadFleetPolicy reads the policy file that ships to the fleet, from the repo,
// through the SAME loader the node uses.
func loadFleetPolicy(t *testing.T) *GrantPolicyConfig {
	t.Helper()
	source := filepath.Join("..", "..", "..", "deployment", "license", "grant-policy.json")
	body, err := os.ReadFile(source)
	if err != nil {
		t.Fatalf("read deployment/license/grant-policy.json: %v", err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, GrantPolicyFileName), body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadGrantPolicyConfig(root)
	if err != nil {
		t.Fatalf("the file that ships to the fleet does not load: %v", err)
	}
	return cfg
}

// Owner 2026-10-02: a paid module is key-protected on SDN (or shipped inside the
// Sandcastle gallery, which never asks SDN), so with an EMPTY allowlist the
// fleet policy refuses every paid module and nothing else (ffm is free).
func TestFleetPolicyClosesThePaidModules(t *testing.T) {
	cfg := loadFleetPolicy(t)

	want := map[string]bool{
		"com.orbpro.fastest-path":               true,
		"com.orbpro.sensor-shaders":             true,
		"com.orbpro.sensor-shaders.glsl-bundle": true,
		"com.orbpro.rf-antenna-pattern":         true,
		"com.orbpro.rf-atmospheric-gaseous":     true,
		"com.orbpro.rf-ber-modulation":          true,
		"com.orbpro.rf-cloud-fog":               true,
		"com.orbpro.rf-diffraction":             true,
		"com.orbpro.rf-doppler-fresnel":         true,
		"com.orbpro.rf-empirical":               true,
		"com.orbpro.rf-fspl":                    true,
		"com.orbpro.rf-link-budget":             true,
		"com.orbpro.rf-longley-rice":            true,
		"com.orbpro.rf-rain":                    true,
	}
	for _, id := range liveCatalogModuleIDs {
		// Every live entry has an EMPTY allowlist — that is the audited fact.
		decision := EvaluatePublication(&PluginAsset{ID: id, Version: "1.0.0"}, cfg)
		if decision.Publish == want[id] {
			t.Fatalf("%s: publish=%v with an empty allowlist; want %v", id, decision.Publish, !want[id])
		}
	}
}

func TestFleetPolicyKeyProtectsEveryRFModule(t *testing.T) {
	cfg := loadFleetPolicy(t)

	for _, id := range liveCatalogModuleIDs {
		if len(id) < 14 || id[:14] != "com.orbpro.rf-" {
			continue
		}
		resolved := cfg.Resolve(id, "")
		if resolved.Policy != GrantPolicyAllowlist {
			t.Fatalf("%s resolved to %q, want %q — a paid module is never open on SDN", id, resolved.Policy,
				GrantPolicyAllowlist)
		}
	}
}

// The licensing client module is load-bearing: close it and no client can run
// the challenge that every other policy depends on.
func TestFleetPolicyKeepsTheLicensingClientReachable(t *testing.T) {
	cfg := loadFleetPolicy(t)

	if !EvaluatePublication(&PluginAsset{ID: "licensing", Version: "0.1.0"}, cfg).Publish {
		t.Fatal("the licensing client module was refused; that closes the entire delivery lane")
	}
}

// The file must NOT carry a blanket wildcard: a module published tomorrow has
// to be entitled or declared, not silently adopted into the "for now".
func TestFleetPolicyDoesNotBlanketWildcardNewModules(t *testing.T) {
	cfg := loadFleetPolicy(t)

	decision := EvaluatePublication(&PluginAsset{ID: "com.orbpro.some-future-paid-module", Version: "1.0.0"}, cfg)

	if decision.Publish {
		t.Fatal("a module that did not exist at audit time was admitted; the policy file has a blanket wildcard " +
			"and new modules inherit an openness nobody declared for them")
	}
}

// The owner's future flip, exercised against the real file.
func TestFleetPolicyLockdownSwitchClosesEverything(t *testing.T) {
	cfg := loadFleetPolicy(t)
	cfg.EnforceAllowlistOnly = true

	for _, id := range liveCatalogModuleIDs {
		if EvaluatePublication(&PluginAsset{ID: id}, cfg).Publish {
			t.Fatalf("%s survived enforce_allowlist_only", id)
		}
	}
}

// Owner 2026-12-14 (#2283): com.spaceaware.ai-assistant* is encrypted and
// delivered only through the interactive $LCH/$LPF/$LGR grants system
// (static /artifacts/open-grant/ disabled). For now any authenticated account
// proving its account key (allowed_xpubs: ["*"]) may request; empty allowlists
// remain fail-closed and anonymous requests are refused.
func TestFleetPolicyAIAssistantRequiresAuthenticatedGrantOnly(t *testing.T) {
	cfg := loadFleetPolicy(t)
	const moduleID = "com.spaceaware.ai-assistant"

	resolved := cfg.Resolve(moduleID, "")
	if resolved.Policy != GrantPolicyAllowlist || resolved.Pinned {
		t.Fatalf("%s resolved = %+v, want {Policy:%q Pinned:false}", moduleID, resolved, GrantPolicyAllowlist)
	}
	if cfg.AllowsOpenGrantArtifact(moduleID) {
		t.Fatalf("%s AllowsOpenGrantArtifact = true, want false", moduleID)
	}
	if cfg.AllowsOpenGrantArtifact(moduleID + ".harness") {
		t.Fatalf("%s.harness AllowsOpenGrantArtifact = true, want false", moduleID)
	}

	if dec := EvaluatePublication(&PluginAsset{ID: moduleID, Version: "0.1.0"}, cfg); dec.Publish || dec.Policy != GrantPolicyAllowlist {
		t.Fatalf("%s empty allowlist = {Publish:%v Policy:%q}, want fail-closed allowlist refusal", moduleID, dec.Publish, dec.Policy)
	}
	if err := cfg.CheckPublish(moduleID, GrantPolicyAllowlist, []string{AnyAccountXpub}); err != nil {
		t.Fatalf("%s CheckPublish(allowlist, [\"*\"]) failed: %v", moduleID, err)
	}
	anyAccountAsset := &PluginAsset{
		ID:           moduleID,
		Version:      "0.1.0",
		GrantPolicy:  GrantPolicyAllowlist,
		AllowedXpubs: []string{AnyAccountXpub},
	}
	if dec := EvaluatePublication(anyAccountAsset, cfg); !dec.Publish || dec.Policy != GrantPolicyAllowlist {
		t.Fatalf("%s allowlist + [\"*\"] = {Publish:%v Policy:%q Reason:%q}, want published allowlist", moduleID, dec.Publish, dec.Policy, dec.Reason)
	}
	const signInKey64Hex = "44c4df446b575f440c19bdc2fb9c78235a2fab1c32cbc1f4070debad0664abb4"
	if err := cfg.CheckPublish(moduleID, GrantPolicyAllowlist, []string{signInKey64Hex}); err == nil || !strings.Contains(err.Error(), "64 hex characters") {
		t.Fatalf("%s CheckPublish(64-hex sign-in key) = %v, want 64-hex sign-in key rejection", moduleID, err)
	}
}

// Keep pinned-allowlist policy enforcement covered against the real fleet
// policy using com.digitalarsenal.closed.rpo-engagement-guidance.
func TestFleetPolicyPinnedAllowlistEnforcementOnRPOGuidance(t *testing.T) {
	cfg := loadFleetPolicy(t)
	const (
		pinnedID  = "com.digitalarsenal.closed.rpo-engagement-guidance"
		validXpub = "xpub6BemYiVNp19ZzJTueGRntXKMmGmFBpX9PjdWVM6kV7tYZJjbvANcw1QrNgQLW9o1q8rocABk9B6PedenYvvNsH6f6PznKgfDrjKjM2JX7WG"
	)

	resolved := cfg.Resolve(pinnedID, GrantPolicyOpen)
	if resolved.Policy != GrantPolicyAllowlist || !resolved.Pinned {
		t.Fatalf("%s resolved with catalog=open = %+v, want {Policy:%q Pinned:true}", pinnedID, resolved, GrantPolicyAllowlist)
	}

	if err := cfg.CheckPublish(pinnedID, GrantPolicyOpen, []string{validXpub}); err == nil || !strings.Contains(err.Error(), `pinned to "allowlist"`) {
		t.Fatalf("%s CheckPublish(open) = %v, want pinned refusal", pinnedID, err)
	}
	if err := cfg.CheckPublish(pinnedID, GrantPolicyAllowlist, []string{AnyAccountXpub}); err == nil || !strings.Contains(err.Error(), "any account") {
		t.Fatalf("%s CheckPublish([\"*\"]) = %v, want pinned any-account refusal", pinnedID, err)
	}
	if err := cfg.CheckPublish(pinnedID, GrantPolicyAllowlist, nil); err == nil || !strings.Contains(err.Error(), "empty allowed_xpubs") {
		t.Fatalf("%s CheckPublish(empty) = %v, want pinned empty-list refusal", pinnedID, err)
	}
	if err := cfg.CheckPublish(pinnedID, GrantPolicyAllowlist, []string{validXpub}); err != nil {
		t.Fatalf("%s CheckPublish(named xpub) failed: %v", pinnedID, err)
	}

	for name, asset := range map[string]*PluginAsset{
		"open-empty":    {ID: pinnedID, Version: "0.1.0", GrantPolicy: GrantPolicyOpen},
		"empty":         {ID: pinnedID, Version: "0.1.0", GrantPolicy: GrantPolicyAllowlist},
		"any-account":   {ID: pinnedID, Version: "0.1.0", GrantPolicy: GrantPolicyAllowlist, AllowedXpubs: []string{AnyAccountXpub}},
		"open-wildcard": {ID: pinnedID, Version: "0.1.0", GrantPolicy: GrantPolicyOpen, AllowedXpubs: []string{AnyAccountXpub}},
	} {
		if dec := EvaluatePublication(asset, cfg); dec.Publish {
			t.Fatalf("%s (%s) EvaluatePublication published under pinned rule: %+v", pinnedID, name, dec)
		}
	}

	entitled := &PluginAsset{
		ID:           pinnedID,
		Version:      "0.1.0",
		GrantPolicy:  GrantPolicyAllowlist,
		AllowedXpubs: []string{validXpub},
	}
	if dec := EvaluatePublication(entitled, cfg); !dec.Publish || dec.Policy != GrantPolicyAllowlist || !dec.Pinned {
		t.Fatalf("%s (named xpub) EvaluatePublication = %+v, want {Publish:true Policy:%q Pinned:true}", pinnedID, dec, GrantPolicyAllowlist)
	}
}
