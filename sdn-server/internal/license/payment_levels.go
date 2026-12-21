package license

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	stf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/STF"
	flatbuffers "github.com/google/flatbuffers/go"
)

var (
	ErrPaymentLevelNotFound      = errors.New("license: payment level not found")
	ErrPaymentLevelCycleDetected = errors.New("license: payment level inheritance cycle detected")
)

// ResolvedPaymentLevel is the flattened, dependency-closed view of one
// operator-configured payment level (zero hardcoded paid tiers in Go).
type ResolvedPaymentLevel struct {
	Rule              PaymentLevelRule
	InheritedChain    []string // bottom-up ancestors including self
	DirectModules     []string // patterns/IDs assigned directly or via inheritance
	AutoBundledDeps   []string // transitive dependency closure added automatically
	AllModules        []string // union of DirectModules + AutoBundledDeps
	AllDataLanes      []string
	EffectiveStorage  uint64
	EffectiveRelayRPM uint32
	EffectiveSeats    uint32
}

// LevelEntitlement binds a subject (user peer/xpub) or hierarchical $OGR group
// ID to an active payment level and key epoch without flat allowed_xpubs bloat.
type LevelEntitlement struct {
	GrantID      string
	SubjectID    string // buyer peerID/xpub (empty if group-only)
	GroupID      string // $OGR group ID (empty if individual)
	LevelID      string
	Epoch        uint64
	ExpiresAt    time.Time
	Revoked      bool
	RevokeReason string
}

// PaymentLevelCatalog manages hot-reloadable payment levels, transitive module
// dependency-closure bundling, canonical $STF emission, and live group-aware
// entitlement checks (#3359).
type PaymentLevelCatalog struct {
	mu           sync.RWMutex
	version      uint64
	levels       map[string]PaymentLevelRule
	deps         map[string][]string
	entitlements map[string]*LevelEntitlement // grantID -> entitlement
	bySubject    map[string][]string          // subjectID -> []grantID
	byGroup      map[string][]string          // groupID -> []grantID
	epochByLevel map[string]uint64
}

func NewPaymentLevelCatalog() *PaymentLevelCatalog {
	return &PaymentLevelCatalog{
		levels:       make(map[string]PaymentLevelRule),
		deps:         make(map[string][]string),
		entitlements: make(map[string]*LevelEntitlement),
		bySubject:    make(map[string][]string),
		byGroup:      make(map[string][]string),
		epochByLevel: make(map[string]uint64),
	}
}

// ReloadFromPolicy atomically replaces the live payment levels and module
// dependency graph from a GrantPolicyConfig with zero daemon restart.
func (c *PaymentLevelCatalog) ReloadFromPolicy(cfg *GrantPolicyConfig) error {
	if cfg == nil {
		return nil
	}
	nextLevels := make(map[string]PaymentLevelRule, len(cfg.PaymentLevels))
	for _, lvl := range cfg.PaymentLevels {
		id := strings.ToLower(strings.TrimSpace(lvl.ID))
		if id == "" {
			return fmt.Errorf("license: payment level id is required")
		}
		lvl.ID = id
		lvl.Inherits = strings.ToLower(strings.TrimSpace(lvl.Inherits))
		nextLevels[id] = lvl
	}
	// Validate inheritance graph is acyclic before swapping.
	for id := range nextLevels {
		seen := map[string]bool{id: true}
		cur := nextLevels[id].Inherits
		for cur != "" {
			if seen[cur] {
				return fmt.Errorf("%w: %s -> ... -> %s", ErrPaymentLevelCycleDetected, id, cur)
			}
			seen[cur] = true
			parent, ok := nextLevels[cur]
			if !ok {
				return fmt.Errorf("%w: parent %q referenced by %q", ErrPaymentLevelNotFound, cur, id)
			}
			cur = parent.Inherits
		}
	}

	nextDeps := make(map[string][]string, len(cfg.ModuleDependencies))
	for mod, reqs := range cfg.ModuleDependencies {
		m := strings.TrimSpace(mod)
		if m == "" {
			continue
		}
		clean := make([]string, 0, len(reqs))
		for _, r := range reqs {
			if tr := strings.TrimSpace(r); tr != "" {
				clean = append(clean, tr)
			}
		}
		nextDeps[m] = clean
	}

	c.mu.Lock()
	c.levels = nextLevels
	c.deps = nextDeps
	c.version++
	for id := range nextLevels {
		if c.epochByLevel[id] == 0 {
			c.epochByLevel[id] = 1
		}
	}
	c.mu.Unlock()
	return nil
}

// ReloadFromRoot reloads grant-policy.json from pluginRoot on the fly without
// restarting the daemon.
func (c *PaymentLevelCatalog) ReloadFromRoot(pluginRoot string) error {
	cfg, err := LoadGrantPolicyConfig(pluginRoot)
	if err != nil {
		return err
	}
	return c.ReloadFromPolicy(cfg)
}

// AssignModuleToLevel dynamically assigns moduleID to levelID (updating price
// if priceCents != nil) and advances the catalog version with zero restart.
func (c *PaymentLevelCatalog) AssignModuleToLevel(levelID, moduleID string, priceCents *uint64) error {
	lid := strings.ToLower(strings.TrimSpace(levelID))
	mid := strings.TrimSpace(moduleID)
	if lid == "" || mid == "" {
		return fmt.Errorf("license: level_id and module_id are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	lvl, ok := c.levels[lid]
	if !ok {
		return fmt.Errorf("%w: %s", ErrPaymentLevelNotFound, lid)
	}
	found := false
	for _, existing := range lvl.Modules {
		if existing == mid {
			found = true
			break
		}
	}
	if !found {
		lvl.Modules = append(lvl.Modules, mid)
	}
	if priceCents != nil {
		v := *priceCents
		lvl.MonthlyPriceCents = &v
	}
	c.levels[lid] = lvl
	c.version++
	return nil
}

// Version returns the monotonically increasing hot-reload generation counter.
func (c *PaymentLevelCatalog) Version() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// ResolveLevel flattens levelID's inheritance chain and computes its transitive
// module dependency closure so buyers never hit missing-dependency 403s.
func (c *PaymentLevelCatalog) ResolveLevel(levelID string) (*ResolvedPaymentLevel, error) {
	lid := strings.ToLower(strings.TrimSpace(levelID))
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.resolveLevelLocked(lid)
}

func (c *PaymentLevelCatalog) resolveLevelLocked(lid string) (*ResolvedPaymentLevel, error) {
	rule, ok := c.levels[lid]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPaymentLevelNotFound, lid)
	}

	// Build bottom-up chain [rootAncestor, ..., self].
	chain := make([]PaymentLevelRule, 0, 8)
	cur := lid
	for cur != "" {
		r, exists := c.levels[cur]
		if !exists {
			return nil, fmt.Errorf("%w: %s", ErrPaymentLevelNotFound, cur)
		}
		chain = append(chain, r)
		cur = r.Inherits
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	chainIDs := make([]string, 0, len(chain))
	directSet := make(map[string]struct{})
	laneSet := make(map[string]struct{})
	var maxStorage uint64
	var maxRelay uint32
	var maxSeats uint32
	for _, r := range chain {
		chainIDs = append(chainIDs, r.ID)
		for _, m := range r.Modules {
			if tr := strings.TrimSpace(m); tr != "" {
				directSet[tr] = struct{}{}
			}
		}
		for _, l := range r.DataLanes {
			if tr := strings.TrimSpace(l); tr != "" {
				laneSet[tr] = struct{}{}
			}
		}
		if r.StorageQuotaBytes > maxStorage {
			maxStorage = r.StorageQuotaBytes
		}
		if r.RelayQuotaPerMin > maxRelay {
			maxRelay = r.RelayQuotaPerMin
		}
		if r.SeatLimit > maxSeats {
			maxSeats = r.SeatLimit
		}
	}

	// Transitive dependency-closure BFS across declared ModuleDependencies.
	allSet := make(map[string]struct{}, len(directSet))
	queue := make([]string, 0, len(directSet))
	for m := range directSet {
		allSet[m] = struct{}{}
		queue = append(queue, m)
	}
	// Also seed any exact module IDs in c.deps matching a wildcard rule in directSet.
	for depMod := range c.deps {
		for pat := range directSet {
			if matchModulePattern(pat, depMod) {
				if _, seen := allSet[depMod]; !seen {
					allSet[depMod] = struct{}{}
					queue = append(queue, depMod)
				}
			}
		}
	}
	autoDeps := make(map[string]struct{})
	for len(queue) > 0 {
		head := queue[0]
		queue = queue[1:]
		for _, dep := range c.deps[head] {
			if _, seen := allSet[dep]; !seen {
				allSet[dep] = struct{}{}
				autoDeps[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}

	directList := sortedKeys(directSet)
	autoList := sortedKeys(autoDeps)
	allList := sortedKeys(allSet)
	laneList := sortedKeys(laneSet)

	return &ResolvedPaymentLevel{
		Rule:              rule,
		InheritedChain:    chainIDs,
		DirectModules:     directList,
		AutoBundledDeps:   autoList,
		AllModules:        allList,
		AllDataLanes:      laneList,
		EffectiveStorage:  maxStorage,
		EffectiveRelayRPM: maxRelay,
		EffectiveSeats:    maxSeats,
	}, nil
}

// LevelIncludesModule reports whether levelID (including inheritance and
// automatic transitive dependency closure) covers moduleID.
func (c *PaymentLevelCatalog) LevelIncludesModule(levelID, moduleID string) bool {
	resolved, err := c.ResolveLevel(levelID)
	if err != nil {
		return false
	}
	target := strings.TrimSpace(moduleID)
	for _, pat := range resolved.AllModules {
		if matchModulePattern(pat, target) {
			return true
		}
	}
	return false
}

// GrantEntitlement registers an active subject- or $OGR-group-scoped payment
// level entitlement.
func (c *PaymentLevelCatalog) GrantEntitlement(ent LevelEntitlement) error {
	gid := strings.TrimSpace(ent.GrantID)
	lid := strings.ToLower(strings.TrimSpace(ent.LevelID))
	if gid == "" || lid == "" {
		return fmt.Errorf("license: grant_id and level_id are required")
	}
	if strings.TrimSpace(ent.SubjectID) == "" && strings.TrimSpace(ent.GroupID) == "" {
		return fmt.Errorf("license: entitlement requires subject_id or group_id")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.levels[lid]; !ok {
		return fmt.Errorf("%w: %s", ErrPaymentLevelNotFound, lid)
	}
	cp := ent
	cp.GrantID = gid
	cp.LevelID = lid
	cp.SubjectID = strings.TrimSpace(ent.SubjectID)
	cp.GroupID = strings.TrimSpace(ent.GroupID)
	if cp.Epoch == 0 {
		cp.Epoch = c.epochByLevel[lid]
		if cp.Epoch == 0 {
			cp.Epoch = 1
		}
	}
	c.entitlements[gid] = &cp
	if cp.SubjectID != "" {
		c.bySubject[cp.SubjectID] = appendUniqueStr(c.bySubject[cp.SubjectID], gid)
	}
	if cp.GroupID != "" {
		c.byGroup[cp.GroupID] = appendUniqueStr(c.byGroup[cp.GroupID], gid)
	}
	return nil
}

// RevokeEntitlement immediately revokes grantID and advances the affected
// payment level's key epoch.
func (c *PaymentLevelCatalog) RevokeEntitlement(grantID, reason string) (uint64, error) {
	gid := strings.TrimSpace(grantID)
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entitlements[gid]
	if !ok {
		return 0, fmt.Errorf("license: entitlement %q not found", gid)
	}
	ent.Revoked = true
	ent.RevokeReason = strings.TrimSpace(reason)
	c.epochByLevel[ent.LevelID]++
	return c.epochByLevel[ent.LevelID], nil
}

// IsEntitled evaluates whether subjectID (plus any active $OGR groupIDs it
// belongs to) is entitled to moduleID at timestamp now — supporting individual
// buyers, hierarchical org groups, and zero-price free/open levels.
func (c *PaymentLevelCatalog) IsEntitled(subjectID string, activeGroupIDs []string, moduleID string, now time.Time) (bool, string) {
	target := strings.TrimSpace(moduleID)
	if target == "" {
		return false, ""
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	// 1. Check any zero-price (free) level that covers moduleID.
	for lid, rule := range c.levels {
		if rule.MonthlyPriceCents != nil && *rule.MonthlyPriceCents == 0 && rule.PriceLabel == "" {
			if res, err := c.resolveLevelLocked(lid); err == nil {
				for _, pat := range res.AllModules {
					if matchModulePattern(pat, target) {
						return true, lid
					}
				}
			}
		}
	}

	// 2. Check active subject-direct entitlements.
	checkGrantList := func(grantIDs []string) (bool, string) {
		for _, gid := range grantIDs {
			ent := c.entitlements[gid]
			if ent == nil || ent.Revoked {
				continue
			}
			if !ent.ExpiresAt.IsZero() && now.After(ent.ExpiresAt) {
				continue
			}
			if res, err := c.resolveLevelLocked(ent.LevelID); err == nil {
				for _, pat := range res.AllModules {
					if matchModulePattern(pat, target) {
						return true, ent.LevelID
					}
				}
			}
		}
		return false, ""
	}

	if sub := strings.TrimSpace(subjectID); sub != "" {
		if ok, lid := checkGrantList(c.bySubject[sub]); ok {
			return true, lid
		}
	}
	// 3. Check active hierarchical $OGR group entitlements.
	for _, grp := range activeGroupIDs {
		if g := strings.TrimSpace(grp); g != "" {
			if ok, lid := checkGrantList(c.byGroup[g]); ok {
				return true, lid
			}
		}
	}
	return false, ""
}

// BuildCanonicalSTF encodes levelID into a canonical SDS v1.363.0 $STF
// StorefrontListing FlatBuffer carrying server-authoritative pricing and
// accepted Gateway Token Mode payment methods.
func (c *PaymentLevelCatalog) BuildCanonicalSTF(providerPeerID, providerEPMCID, levelID string) ([]byte, error) {
	resolved, err := c.ResolveLevel(levelID)
	if err != nil {
		return nil, err
	}
	b := flatbuffers.NewBuilder(512)

	// Encode resolved modules as PricingTier FEATURES.
	featOffs := make([]flatbuffers.UOffsetT, len(resolved.AllModules))
	for i, m := range resolved.AllModules {
		featOffs[i] = b.CreateString(m)
	}
	stf.PricingTierStartFEATURESVector(b, len(featOffs))
	for i := len(featOffs) - 1; i >= 0; i-- {
		b.PrependUOffsetT(featOffs[i])
	}
	featVec := b.EndVector(len(featOffs))

	tierNameOff := b.CreateString(resolved.Rule.ID)
	curr := strings.ToUpper(strings.TrimSpace(resolved.Rule.Currency))
	if curr == "" {
		curr = "USD"
	}
	currOff := b.CreateString(curr)
	descOff := b.CreateString(resolved.Rule.Name)
	var priceAmt uint64
	if resolved.Rule.MonthlyPriceCents != nil {
		priceAmt = *resolved.Rule.MonthlyPriceCents
	}

	stf.PricingTierStart(b)
	stf.PricingTierAddNAME(b, tierNameOff)
	stf.PricingTierAddPRICE_AMOUNT(b, priceAmt)
	stf.PricingTierAddPRICE_CURRENCY(b, currOff)
	stf.PricingTierAddDURATION_DAYS(b, 30)
	stf.PricingTierAddDESCRIPTION(b, descOff)
	stf.PricingTierAddFEATURES(b, featVec)
	tierOff := stf.PricingTierEnd(b)

	stf.STFStartPRICINGVector(b, 1)
	b.PrependUOffsetT(tierOff)
	pricingVec := b.EndVector(1)

	listingIDOff := b.CreateString("level:" + resolved.Rule.ID)
	provPeerOff := b.CreateString(strings.TrimSpace(providerPeerID))
	provEPMOff := b.CreateString(strings.TrimSpace(providerEPMCID))
	titleOff := b.CreateString(resolved.Rule.Name)
	noteOff := b.CreateString(resolved.Rule.Note)

	stf.STFStart(b)
	stf.STFAddLISTING_ID(b, listingIDOff)
	stf.STFAddPROVIDER_PEER_ID(b, provPeerOff)
	if strings.TrimSpace(providerEPMCID) != "" {
		stf.STFAddPROVIDER_EPM_CID(b, provEPMOff)
	}
	stf.STFAddTITLE(b, titleOff)
	if resolved.Rule.Note != "" {
		stf.STFAddDESCRIPTION(b, noteOff)
	}
	stf.STFAddACCESS_TYPE(b, stf.EnumValuesaccessCategory["Subscription"])
	stf.STFAddENCRYPTION_REQUIRED(b, true)
	stf.STFAddPRICING(b, pricingVec)
	stf.STFAddVERSION(b, uint32(c.Version()))
	stf.STFAddACTIVE(b, true)
	stf.STFAddCREATED_AT(b, uint64(time.Now().UTC().Unix()))
	stf.FinishSizePrefixedSTFBuffer(b, stf.STFEnd(b))

	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out, nil
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func appendUniqueStr(slice []string, val string) []string {
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	return append(slice, val)
}
