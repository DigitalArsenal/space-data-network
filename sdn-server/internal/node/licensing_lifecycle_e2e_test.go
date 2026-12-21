package node

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gocid "github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

// The licensing module's publications over their life, on the real licensing
// module, the node's real ipfs capability and pin policy, and the node's own
// store as the pin ledger, against a Kubo that stops answering adds the way
// Kubo does while it collects garbage (stack #1989, #2785):
//
//  1. a publish while Kubo does not answer fails inside the module, which
//     returns: it is not cut off, and the instance serves the next publish;
//  2. an instance that ran out of memory (what eleven cut-off publishes left
//     on host-01) is replaced by the node, with its catalog, and publishes;
//  3. an instance poisoned by a trap is replaced the same way, and grants;
//  4. publishing a new version and retiring the old one unpins the old
//     version's Kubo copy, and only that one;
//  5. a copy left pinned by a version retired before the node started is
//     unpinned once the catalog is published.
func TestLicensingPublicationLifecycle(t *testing.T) {
	const moduleID = "com.orbpro.ffm"

	kubo := newCollectingKubo(t)

	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "store"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	pins, err := pinpolicy.New(kubo.server.URL, store)
	if err != nil {
		t.Fatalf("pinpolicy.New: %v", err)
	}

	reg := writeTestPluginRegistryWithGrantPolicy(t, &license.GrantPolicyConfig{DefaultPolicy: license.GrantPolicyOpen},
		license.PluginCatalogEntry{
			ID: moduleID, Version: "1.0.0", RequiredScope: "orbpro.default",
			EncryptedPath: "ffm.wasm.enc", KeyPath: "ffm.key",
			ContentType: "application/wasm+encrypted", MaxGrantTimeoutMs: 30_000,
		})
	// The size of the live ffm module: 3 MB, as large as a tenth of the
	// licensing module's fixed 32 MB.
	addVersion(t, reg, moduleID, "1.0.0", 3_001_835)

	mod := newLicensingTestModuleWithIPFS(t, caps.NewIPFSCapFactory(kubo.server.URL, nil, pins))
	t.Cleanup(func() { _ = mod.Close() })

	previousCopies := licensingCopies
	licensingCopies = &licensingCopyBook{byKey: map[string]string{}}
	previousSchedule := scheduleLicensingRetirement
	var dueMu sync.Mutex
	var due []func()
	scheduleLicensingRetirement = func(_ time.Duration, f func()) {
		dueMu.Lock()
		due = append(due, f)
		dueMu.Unlock()
	}
	previousInterval := licensingHealMinInterval
	licensingHealMinInterval = 0
	t.Cleanup(func() {
		licensingCopies = previousCopies
		scheduleLicensingRetirement = previousSchedule
		licensingHealMinInterval = previousInterval
	})
	licensingCopies.use(pins, mod.ID())

	if err := bootstrapLicensingModule(mod, reg); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	healer := newLicensingHealer(context.Background(), mod, reg, nil)
	healer.watch()
	v1Copy := licensingCopies.copyOf(moduleID + ":1.0.0")
	if v1Copy == "" || !kubo.pinned(v1Copy) {
		t.Fatalf("version 1.0.0 published without a pinned Kubo copy (copy %q)", v1Copy)
	}

	grantable := func(requestID, version string) error {
		t.Helper()
		response, err := handleChallengeRequest(mod, buildChallengeRequestFrame(requestID, moduleID, version,
			"requester.orbpro.test", "localhost", "provider.orbpro.test"))
		if err != nil {
			return err
		}
		if messageType, _ := decodeChallengeHeader(t, response); messageType != 1 {
			return fmt.Errorf("the challenge for %s %s answered message type %d, not a challenge", moduleID, version, messageType)
		}
		return nil
	}
	// waitForGeneration waits until instance want serves with its catalog.
	waitForGeneration := func(want uint64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for healer.loadedGeneration() < want {
			if time.Now().After(deadline) {
				t.Fatalf("the faulted instance was not replaced: instance %d serves its catalog (generation %d), want %d", healer.loadedGeneration(), mod.Generation(), want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// 1. Kubo collects garbage: its adds get no answer.
	kubo.collecting.Store(true)
	started := time.Now()
	err = publishCatalogAssets(mod, reg, []string{moduleID})
	took := time.Since(started)
	kubo.collecting.Store(false)
	if err == nil {
		t.Fatal("a publish succeeded while Kubo answered no add")
	}
	if modulert.IsInstanceFault(err) || errors.Is(err, wasmrt.ErrExecutionTimeout) {
		t.Fatalf("the publish was cut off while it waited for Kubo, after %s: %v", took.Round(time.Millisecond), err)
	}
	if took < caps.IPFSCallTimeout {
		t.Fatalf("the publish ended after %s, before its add could time out (%s): %v", took, caps.IPFSCallTimeout, err)
	}
	if err := publishCatalogAssets(mod, reg, []string{moduleID}); err != nil {
		t.Fatalf("the instance did not serve the publish after Kubo answered again: %v", err)
	}
	if mod.Generation() != 0 {
		t.Fatalf("the instance was replaced (generation %d) after a publish that failed cleanly", mod.Generation())
	}

	// 2. The instance has no memory left.
	for {
		if _, err := mod.Mod().AllocateSize(1 << 20); err != nil {
			if !errors.Is(err, wasmrt.ErrAllocFailed) {
				t.Fatalf("filling the module's memory: %v", err)
			}
			break
		}
	}
	err = publishCatalogAssets(mod, reg, []string{moduleID})
	if !modulert.IsInstanceFault(err) {
		t.Fatalf("a publish into a full instance answered %v, not an instance fault", err)
	}
	waitForGeneration(1)
	if err := publishCatalogAssets(mod, reg, []string{moduleID}); err != nil {
		t.Fatalf("the replaced instance did not publish: %v", err)
	}
	if err := grantable("after-memory", "1.0.0"); err != nil {
		t.Fatalf("the replaced instance does not grant: %v", err)
	}

	// 3. A trap poisons the instance.
	mod.Mod().MarkPoisoned(errors.New("e2e: a trap in the key server"))
	if err := grantable("poisoned", "1.0.0"); !modulert.IsInstanceFault(err) {
		t.Fatalf("a challenge to a poisoned instance answered %v, not an instance fault", err)
	}
	waitForGeneration(2)
	if err := grantable("after-trap", "1.0.0"); err != nil {
		t.Fatalf("the instance that replaced the poisoned one does not grant: %v", err)
	}

	// 4. Version 1.0.1 replaces 1.0.0, which is retired.
	addVersion(t, reg, moduleID, "1.0.1", 3_001_835)
	if err := publishCatalogAssets(mod, reg, []string{moduleID}); err != nil {
		t.Fatalf("publish 1.0.1: %v", err)
	}
	v2Copy := licensingCopies.copyOf(moduleID + ":1.0.1")
	if v2Copy == "" || v2Copy == v1Copy || !kubo.pinned(v2Copy) {
		t.Fatalf("version 1.0.1 has no pinned copy of its own (copy %q, 1.0.0's %q)", v2Copy, v1Copy)
	}
	dueMu.Lock()
	retirements := due
	due = nil
	dueMu.Unlock()
	if len(retirements) == 0 {
		t.Fatal("publishing 1.0.1 scheduled no retirement of 1.0.0")
	}
	for _, retire := range retirements {
		retire()
	}
	if kubo.pinned(v1Copy) {
		t.Fatalf("the retired version 1.0.0 still holds its Kubo copy %s", v1Copy)
	}
	if !kubo.pinned(v2Copy) {
		t.Fatalf("retiring 1.0.0 unpinned the copy of the current version 1.0.1 (%s)", v2Copy)
	}

	// 5. A copy pinned by a version retired before the node started.
	leftover := addToKubo(t, pins, mod.ID(), "a module version retired before this node started")
	if !kubo.pinned(leftover) {
		t.Fatal("the leftover copy was not pinned")
	}
	dropStaleLicensingCopies(context.Background(), nil)
	if kubo.pinned(leftover) {
		t.Fatalf("the copy %s of a version no longer published is still pinned", leftover)
	}
	if !kubo.pinned(v2Copy) {
		t.Fatalf("dropping old copies unpinned the current version's copy %s", v2Copy)
	}
}

// TestLicensingRetainedPreviousVersionsLifecycle verifies persisted multi-version
// module retention across ships, retirement scheduling, Kubo pin hygiene, and
// daemon restarts (stack #2678).
func TestLicensingRetainedPreviousVersionsLifecycle(t *testing.T) {
	const moduleID = "com.example.interactive-core"

	kubo := newCollectingKubo(t)
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "store"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	pins, err := pinpolicy.New(kubo.server.URL, store)
	if err != nil {
		t.Fatalf("pinpolicy.New: %v", err)
	}

	// Validate repo grant-policy.json carries 2h grace and persisted retention.
	repoPolicy, err := license.LoadGrantPolicyConfig(filepath.Join("..", "..", "..", "deployment", "license"))
	if err != nil {
		t.Fatalf("LoadGrantPolicyConfig(deployment/license): %v", err)
	}
	if repoPolicy.RetireSupersededAfter() != 2*time.Hour {
		t.Fatalf("deployment/license/grant-policy.json RetireSupersededAfter = %s, want 2h", repoPolicy.RetireSupersededAfter())
	}
	if got := repoPolicy.RetainPreviousVersions("com.orbpro.weather-core"); got < 2 {
		t.Fatalf("deployment/license/grant-policy.json RetainPreviousVersions(com.orbpro.weather-core) = %d, want >= 2", got)
	}

	// Reject out-of-range retain_previous_versions values.
	for _, bad := range []int{-1, license.MaxRetainPreviousVersions + 1} {
		cfg := &license.GrantPolicyConfig{
			Modules: []license.GrantPolicyRule{{
				Match:                  moduleID,
				Policy:                 license.GrantPolicyOpen,
				RetainPreviousVersions: bad,
			}},
		}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected Validate() error for retain_previous_versions=%d", bad)
		}
	}

	openGrantFalse := false
	graceSeconds := 7200
	reg := writeTestPluginRegistryWithGrantPolicy(t, &license.GrantPolicyConfig{
		DefaultPolicy:                license.GrantPolicyAllowlist,
		RetireSupersededAfterSeconds: &graceSeconds,
		Modules: []license.GrantPolicyRule{{
			Match:                  moduleID,
			Policy:                 license.GrantPolicyOpen,
			OpenGrantArtifact:      &openGrantFalse,
			RetainPreviousVersions: 2,
		}},
	}, license.PluginCatalogEntry{
		ID: moduleID, Version: "1.0.0", RequiredScope: "orbpro.default",
		EncryptedPath: "core.wasm.enc", KeyPath: "core.key",
		ContentType: "application/wasm+encrypted", MaxGrantTimeoutMs: 30_000,
		GrantPolicy: license.GrantPolicyOpen,
	})
	addVersion(t, reg, moduleID, "1.0.0", 4096)

	mod := newLicensingTestModuleWithIPFS(t, caps.NewIPFSCapFactory(kubo.server.URL, nil, pins))
	t.Cleanup(func() { _ = mod.Close() })

	previousCopies := licensingCopies
	licensingCopies = &licensingCopyBook{byKey: map[string]string{}}
	previousSchedule := scheduleLicensingRetirement
	var dueMu sync.Mutex
	var due []func()
	scheduleLicensingRetirement = func(_ time.Duration, f func()) {
		dueMu.Lock()
		due = append(due, f)
		dueMu.Unlock()
	}
	t.Cleanup(func() {
		licensingCopies = previousCopies
		scheduleLicensingRetirement = previousSchedule
	})
	licensingCopies.use(pins, mod.ID())

	if err := bootstrapLicensingModule(mod, reg); err != nil {
		t.Fatalf("bootstrap v1.0.0: %v", err)
	}
	v1Copy := licensingCopies.copyOf(moduleID + ":1.0.0")
	if v1Copy == "" || !kubo.pinned(v1Copy) {
		t.Fatalf("v1.0.0 missing pinned Kubo copy %q", v1Copy)
	}

	grantable := func(targetMod *modulert.Module, requestID, version string) error {
		t.Helper()
		response, err := handleChallengeRequest(targetMod, buildChallengeRequestFrame(requestID, moduleID, version,
			"requester.orbpro.test", "localhost", "provider.orbpro.test"))
		if err != nil {
			return err
		}
		if messageType, _ := decodeChallengeHeader(t, response); messageType != 1 {
			return fmt.Errorf("challenge for %s %s returned message type %d, want 1 (challenge)", moduleID, version, messageType)
		}
		return nil
	}

	// Publish v1.1.0 and v1.2.0: both previous versions fit inside retain_previous_versions=2.
	for _, ver := range []string{"1.1.0", "1.2.0"} {
		addVersion(t, reg, moduleID, ver, 4096)
		if err := publishCatalogAssets(mod, reg, []string{moduleID}); err != nil {
			t.Fatalf("publish %s: %v", ver, err)
		}
	}
	dueMu.Lock()
	earlyRetirements := len(due)
	dueMu.Unlock()
	if earlyRetirements != 0 {
		t.Fatalf("expected 0 scheduled retirements while within retain_previous_versions=2, got %d", earlyRetirements)
	}
	for _, ver := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		if err := grantable(mod, "within-window-"+ver, ver); err != nil {
			t.Fatalf("expected %s to remain grantable: %v", ver, err)
		}
	}

	// Publish v1.3.0: v1.2.0 and v1.1.0 stay retained; v1.0.0 falls off the window and retires.
	addVersion(t, reg, moduleID, "1.3.0", 4096)
	if err := publishCatalogAssets(mod, reg, []string{moduleID}); err != nil {
		t.Fatalf("publish 1.3.0: %v", err)
	}
	dueMu.Lock()
	retirements := due
	due = nil
	dueMu.Unlock()
	if len(retirements) != 1 {
		t.Fatalf("expected exactly 1 retirement (v1.0.0) when v1.3.0 exceeds retain_previous_versions=2, got %d", len(retirements))
	}
	for _, retire := range retirements {
		retire()
	}
	if kubo.pinned(v1Copy) {
		t.Fatalf("dropped version v1.0.0 copy %s is still pinned", v1Copy)
	}
	for _, ver := range []string{"1.1.0", "1.2.0", "1.3.0"} {
		copyCID := licensingCopies.copyOf(moduleID + ":" + ver)
		if copyCID == "" || !kubo.pinned(copyCID) {
			t.Fatalf("active/retained version %s lost its Kubo copy %q", ver, copyCID)
		}
		if licensingDeliveryAdmission.IsKeyIDRetired(moduleID + ":" + ver) {
			t.Fatalf("active/retained version %s was unexpectedly retired at admission gate", ver)
		}
		if err := grantable(mod, "post-retire-"+ver, ver); err != nil {
			t.Fatalf("active/retained version %s failed after v1.0.0 retired: %v", ver, err)
		}
	}
	if !licensingDeliveryAdmission.IsKeyIDRetired(moduleID + ":1.0.0") {
		t.Fatal("retired version 1.0.0 was not marked retired at host delivery admission gate")
	}
	for _, keyID := range moduleContentKeyIDs(licensingContentKeyEntries(mod.NodeContext().Config), moduleID) {
		if keyID == moduleID+":1.0.0" {
			t.Fatal("retired version 1.0.0 content_keys entry was not dropped")
		}
	}
	dropStaleLicensingCopies(context.Background(), nil)
	for _, ver := range []string{"1.1.0", "1.2.0", "1.3.0"} {
		copyCID := licensingCopies.copyOf(moduleID + ":" + ver)
		if !kubo.pinned(copyCID) {
			t.Fatalf("dropStaleLicensingCopies unpinned retained/active version %s (%s)", ver, copyCID)
		}
	}

	// Simulate a full daemon restart: reload PluginRegistry from disk into a fresh WASM instance.
	reloadedReg, err := license.LoadPluginRegistry(reg.RootPath())
	if err != nil {
		t.Fatalf("LoadPluginRegistry after restart: %v", err)
	}
	if got := reloadedReg.RetainedVersions(moduleID); len(got) != 2 || got[0].Version != "1.2.0" || got[1].Version != "1.1.0" {
		t.Fatalf("reloaded retained versions = %v, want [1.2.0 1.1.0]", got)
	}
	restartedMod := newLicensingTestModuleWithIPFS(t, caps.NewIPFSCapFactory(kubo.server.URL, nil, pins))
	t.Cleanup(func() { _ = restartedMod.Close() })
	licensingCopies = &licensingCopyBook{byKey: map[string]string{}}
	licensingCopies.use(pins, restartedMod.ID())
	if err := bootstrapLicensingModule(restartedMod, reloadedReg); err != nil {
		t.Fatalf("bootstrap after restart: %v", err)
	}
	for _, ver := range []string{"1.1.0", "1.2.0", "1.3.0"} {
		if licensingDeliveryAdmission.IsKeyIDRetired(moduleID + ":" + ver) {
			t.Fatalf("version %s remained retired after restart", ver)
		}
		if err := grantable(restartedMod, "after-restart-"+ver, ver); err != nil {
			t.Fatalf("version %s failed to grant after daemon restart: %v", ver, err)
		}
	}
	if err := grantable(restartedMod, "after-restart-1.0.0", "1.0.0"); err == nil {
		t.Fatal("retired version 1.0.0 unexpectedly granted after daemon restart")
	}

	// Verify fail-closed lockdown: enforce_allowlist_only with empty allowlist refuses ALL versions.
	lockdownReg := writeTestPluginRegistryWithGrantPolicy(t, &license.GrantPolicyConfig{
		EnforceAllowlistOnly: true,
		Modules: []license.GrantPolicyRule{{
			Match:                  moduleID,
			Policy:                 license.GrantPolicyOpen,
			RetainPreviousVersions: 2,
		}},
	}, license.PluginCatalogEntry{
		ID: moduleID, Version: "1.3.0", RequiredScope: "orbpro.default",
		EncryptedPath: "core.wasm.enc", KeyPath: "core.key",
		ContentType: "application/wasm+encrypted", MaxGrantTimeoutMs: 30_000,
		GrantPolicy: license.GrantPolicyOpen,
	})
	lockdownPlan := planCatalogPublication(lockdownReg, nil)
	if len(lockdownPlan.Admitted) != 0 || len(lockdownPlan.Refused) != 1 || lockdownPlan.Refused[0] != moduleID {
		t.Fatalf("enforce_allowlist_only should refuse %s (and all retained versions); admitted=%d refused=%v",
			moduleID, len(lockdownPlan.Admitted), lockdownPlan.Refused)
	}
}

// copyOf is the content address of keyID's copy in the book.
func (b *licensingCopyBook) copyOf(keyID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byKey[keyID]
}

// addVersion puts version of moduleID in the registry, with a protected bundle
// of about size bytes and a content key of its own.
func addVersion(t *testing.T, reg *license.PluginRegistry, moduleID, version string, size int) {
	t.Helper()
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	// buildRecProtectedContentFixture is an 8-byte payload, then the $REC
	// trailer that carries the $ENC record.
	bundle := append(payload, buildRecProtectedContentFixture(t)[8:]...)
	key := make([]byte, pqcrypto.HybridSeedSize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddEncryptedPlugin(license.EncryptedPluginUpload{
		ID: moduleID, Version: version, RequiredScope: "orbpro.default",
		EncryptedBundle: bundle, KeyMaterial: []byte(base64.RawStdEncoding.EncodeToString(key)),
		ContentType: "application/wasm+encrypted", MaxGrantTimeoutMs: 30_000, GrantPolicy: license.GrantPolicyOpen,
	}); err != nil {
		t.Fatalf("add %s %s: %v", moduleID, version, err)
	}
}

// addToKubo adds data under the module's scope, as its ipfs.add does.
func addToKubo(t *testing.T, pins *pinpolicy.Policy, moduleID, data string) string {
	t.Helper()
	added, err := pins.Scope(pinpolicy.FlowAsset, moduleID).AddBytes(context.Background(), "data", []byte(data), pinpolicy.AddOptions{})
	if err != nil {
		t.Fatalf("add to Kubo: %v", err)
	}
	return added.CID
}

// collectingKubo answers the Kubo RPC calls the pin policy makes. While
// collecting is set it answers no add, as Kubo answers no pinned add while it
// collects garbage: the caller gives up first.
type collectingKubo struct {
	server     *httptest.Server
	collecting atomic.Bool
	closing    chan struct{}
	mu         sync.Mutex
	pins       map[string]bool
}

func newCollectingKubo(t *testing.T) *collectingKubo {
	k := &collectingKubo{pins: map[string]bool{}, closing: make(chan struct{})}
	k.server = httptest.NewServer(http.HandlerFunc(k.serve))
	t.Cleanup(func() {
		close(k.closing)
		k.server.Close()
	})
	return k
}

func (k *collectingKubo) pinned(cid string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.pins[cid]
}

func (k *collectingKubo) serve(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	switch r.URL.Path {
	case "/api/v0/add":
		if k.collecting.Load() {
			// The upload is read, so the server sees the caller hang up.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-k.closing:
			}
			return
		}
		reader, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part, err := reader.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(part)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		digest, err := multihash.Sum(data, multihash.SHA2_256, -1)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cid := gocid.NewCidV1(gocid.Raw, digest).String()
		if query.Get("pin") == "true" {
			k.mu.Lock()
			k.pins[cid] = true
			k.mu.Unlock()
		}
		fmt.Fprintf(w, `{"Name":"data","Hash":%q,"Size":"%d"}`+"\n", cid, len(data))
	case "/api/v0/pin/add":
		cid := query.Get("arg")
		k.mu.Lock()
		k.pins[cid] = true
		k.mu.Unlock()
		fmt.Fprintf(w, `{"Pins":[%q]}`, cid)
	case "/api/v0/pin/rm":
		cid := query.Get("arg")
		k.mu.Lock()
		held := k.pins[cid]
		delete(k.pins, cid)
		k.mu.Unlock()
		if !held {
			http.Error(w, `{"Message":"not pinned or pinned indirectly","Code":0,"Type":"error"}`, http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"Pins":[%q]}`, cid)
	case "/api/v0/pin/ls":
		cid := query.Get("arg")
		if !k.pinned(strings.TrimSpace(cid)) {
			http.Error(w, `{"Message":"not pinned","Code":0,"Type":"error"}`, http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"Keys":{%q:{"Type":"recursive"}}}`, cid)
	default:
		http.Error(w, "not served by this Kubo: "+r.URL.Path, http.StatusNotFound)
	}
}
