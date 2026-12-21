package license

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mr-tron/base58"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// Grant policy — the per-module entitlement rule the provider applies before it
// hands out a module-delivery grant.
//
// WHY THIS EXISTS (graph/tasks/sdn-allowed-xpubs-not-enforced.md, P1): the only
// entitlement control on the wire was PLG.ALLOWED_XPUBS, and the licensing key
// server reads an EMPTY allowlist as "unrestricted". Every module in the live
// catalog was published with an empty allowlist, so a throwaway anonymous
// identity was granted com.orbpro.ffm. The allowlist alone cannot express the
// difference between "nobody bothered to set one" and "this module really is
// open", so it fails open on the exact case that matters.
//
// The policy names that difference. It is declared per module and resolved on
// the HOST, at the admit point where the host provisions publication key
// material into the licensing runtime. The host makes no grant decision — it
// decides only whether a module's content key is provisioned at all, which is
// capability provision, fail-closed, and squarely a connector concern.
const (
	// GrantPolicyAllowlist restricts grants to the module's ALLOWED_XPUBS.
	// It is the DEFAULT and it is fail-closed: an allowlist policy with an
	// EMPTY allowlist publishes nothing, because "restricted to nobody" is
	// the only honest reading of "restricted, list unset".
	GrantPolicyAllowlist = "allowlist"

	// GrantPolicyOpen grants to any identity that passes the licensing
	// challenge (proven ed25519 signing key, live nonce, domain and timeout
	// within policy). It is an explicit, auditable declaration — never a
	// default, never inferred from an empty allowlist.
	GrantPolicyOpen = "open"

	// GrantPolicyLinkKey is GrantPolicyOpen with its reason recorded: the
	// credential is a capability URL whose UUID derives the requester's key
	// (owner directive 2026-08-07, the private sandcastle gallery link). It
	// behaves exactly like "open" on the wire and exists so the "for now" is
	// greppable, is listed on every boot, and can be flipped to "allowlist"
	// by editing one file.
	GrantPolicyLinkKey = "link-key"

	// GrantPolicySubscription requires an active paid entitlement in
	// EntitlementStore (subscription-gated compute offload or commercial tier).
	GrantPolicySubscription = "subscription"

	// DefaultComputeFallbackSignal is emitted in X-SDN-Compute-Fallback when
	// remote compute offload fails closed.
	DefaultComputeFallbackSignal = "browser-local"
)

// ErrModuleAccessDenied indicates that the requested module is internal or
// restricted by grant policy and may not be remotely invoked by the caller.
var ErrModuleAccessDenied = errors.New("module access denied for remote compute offload")

// ComputeOffloadPolicy configures subscription-gated remote WASM execution.
type ComputeOffloadPolicy struct {
	Policy                  string   `json:"policy,omitempty"`
	RequiredPlans           []string `json:"required_plans,omitempty"`
	FallbackSignal          string   `json:"fallback_signal,omitempty"`
	DeniedModules           []string `json:"denied_modules,omitempty"`
	AllowedHydrationSchemas []string `json:"allowed_hydration_schemas,omitempty"`
}

var builtInDeniedComputeModules = map[string]struct{}{
	"licensing": {},
	"ailog":     {},
	"pmm":       {},
}

// restrictedInternalSchemas cannot be hydrated by remote compute offload
// under any configuration.
var restrictedInternalSchemas = map[string]struct{}{
	"ACL.fbs":  {},
	"CLM.fbs":  {},
	"CRD.fbs":  {},
	"ENC.fbs":  {},
	"ENT.fbs":  {},
	"KMF.fbs":  {},
	"KRF.fbs":  {},
	"LCH.fbs":  {},
	"LGR.fbs":  {},
	"LPF.fbs":  {},
	"LWK.fbs":  {},
	"PGR.fbs":  {},
	"PKB.fbs":  {},
	"PLG.fbs":  {},
	"PLHD.fbs": {},
	"PLK.fbs":  {},
	"PLOG.fbs": {},
	"PUR.fbs":  {},
	"REV.fbs":  {},
	"RHD.fbs":  {},
	"STF.fbs":  {},
	"STR.fbs":  {},
	"SUB.fbs":  {},
	"TNR.fbs":  {},
	"TRE.fbs":  {},
	"USR.fbs":  {},
}

// GrantPolicyFileName is the operator-owned policy file, read from the plugin
// root beside catalog.json. It is deliberately NOT a compiled-in table and NOT
// part of the node YAML: flipping a module between open and allowlist must be
// an edit-and-restart, never a code change or a rebuild.
const GrantPolicyFileName = "grant-policy.json"

// GrantPolicyRule maps a module-ID pattern to a policy. Match supports a single
// trailing "*" wildcard ("com.orbpro.rf-*"), which is what a module FAMILY
// needs; anything richer invites the ambiguity this file exists to remove.
//
// Pinned makes an allowlist rule a floor the publisher cannot lower: the
// module's own catalog grant_policy no longer outranks it, a publish or
// entitlement that declares another policy, lists "*" (any account) or lists
// nobody is refused, and a catalog row that does any of these is not
// provisioned. Only an allowlist rule may be pinned.
//
// OpenGrantArtifact controls whether an open module's bundle content key may
// also be exported on the static cacheable /artifacts/open-grant/ route. When
// explicitly false, static open-grant export is disabled (403 no-store) while
// interactive $LCH/$LPF/$LGR module-delivery handshakes remain unaffected.
//
// RetainPreviousVersions keeps the last N superseded encrypted versions of a
// matching module persisted on disk and grantable across publishes and daemon
// restarts (stack #2678). Zero (the default) keeps only the current version
// plus the transient retire_superseded_after_seconds grace window.
type GrantPolicyRule struct {
	Match                  string `json:"match"`
	Policy                 string `json:"policy"`
	Pinned                 bool   `json:"pinned,omitempty"`
	OpenGrantArtifact      *bool  `json:"open_grant_artifact,omitempty"`
	RetainPreviousVersions int    `json:"retain_previous_versions,omitempty"`
	Note                   string `json:"note,omitempty"`
}

// GrantPolicyConfig is the on-disk grant-policy.json format.
type GrantPolicyConfig struct {
	// DefaultPolicy applies to modules that match no rule and declare no
	// policy of their own. Unset means GrantPolicyAllowlist.
	DefaultPolicy string `json:"default_policy,omitempty"`

	// EnforceAllowlistOnly is the operator lockdown switch: when true EVERY
	// module resolves to allowlist regardless of catalog entry or rule. It
	// is the one-line way to end an "open for now" era.
	EnforceAllowlistOnly bool `json:"enforce_allowlist_only,omitempty"`

	// Modules are evaluated in order; the FIRST match wins, so specific
	// module IDs belong above family wildcards.
	Modules []GrantPolicyRule `json:"modules,omitempty"`

	// DeliveryLimits tunes the host's admission of open-policy handshakes on
	// the module-delivery protocol (delivery_admission.go). Unset fields keep
	// the built-in defaults.
	DeliveryLimits *DeliveryLimitsConfig `json:"delivery_limits,omitempty"`

	// RetireSupersededAfterSeconds is how long a module's older versions stay
	// grantable after a newer version of the same module is published. Unset
	// means the default, ten minutes. The maximum is two hours, as long as a
	// page loaded from the previous release can still ask for it; a release
	// whose key is superseded must still stop being handed out. Zero retires
	// at once.
	RetireSupersededAfterSeconds *int `json:"retire_superseded_after_seconds,omitempty"`

	// ComputeOffload configures subscription-gated remote WASM compute offload.
	ComputeOffload *ComputeOffloadPolicy `json:"compute_offload,omitempty"`

	// THPTiers maps ACCESS_TIER names ("OPEN", "COMMERCIAL", "GOVERNMENT")
	// to access policies ("open", "subscription", "allowlist").
	THPTiers map[string]string `json:"thp_tiers,omitempty"`

	// PaymentLevels declares emergent operator-configured payment levels
	// (tiers) with bottom-up inheritance, pricing, modules, data lanes,
	// storage/relay quotas, and accepted processors (#3359). Zero hardcoded
	// paid tiers live in Go.
	PaymentLevels []PaymentLevelRule `json:"payment_levels,omitempty"`

	// ModuleDependencies declares inter-module dependency edges
	// (moduleID -> required dependency moduleIDs) used for automatic
	// transitive dependency-closure bundling when a module is assigned to a
	// payment level (#3359).
	ModuleDependencies map[string][]string `json:"module_dependencies,omitempty"`
}

// PaymentLevelRule is the declarative on-disk payment level configuration read
// from grant-policy.json (hot-reloadable without daemon restart).
type PaymentLevelRule struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Inherits           string   `json:"inherits,omitempty"`
	MonthlyPriceCents  *uint64  `json:"monthly_price_cents,omitempty"`
	PriceLabel         string   `json:"price_label,omitempty"`
	Currency           string   `json:"currency,omitempty"`
	Processors         []string `json:"processors,omitempty"`
	Modules            []string `json:"modules,omitempty"`
	DataLanes          []string `json:"data_lanes,omitempty"`
	StorageQuotaBytes  uint64   `json:"storage_quota_bytes,omitempty"`
	RelayQuotaPerMin   uint32   `json:"relay_quota_per_min,omitempty"`
	SeatLimit          uint32   `json:"seat_limit,omitempty"`
	RequiredAttributes []string `json:"required_attributes,omitempty"`
	Note               string   `json:"note,omitempty"`
}

// DeliveryLimitsConfig is the "delivery_limits" block of grant-policy.json.
type DeliveryLimitsConfig struct {
	// OpenRatePerSecond refills the one node-wide token bucket every open-policy
	// $LCH and $LPF draws from. Default 50.
	OpenRatePerSecond float64 `json:"open_rate_per_second,omitempty"`
	// OpenBurst is that bucket's depth. Default 200.
	OpenBurst int `json:"open_burst,omitempty"`
}

// DefaultRetireSupersededAfter is the grace a superseded module version keeps
// when the operator sets none.
const DefaultRetireSupersededAfter = 10 * time.Minute

// MaxRetireSupersededAfter is the most grace an operator may give a superseded
// module version.
const MaxRetireSupersededAfter = 2 * time.Hour

// MaxRetainPreviousVersions caps how many previous superseded versions a single
// module rule may retain concurrently on disk and in the licensing runtime
// (stack #2678).
const MaxRetainPreviousVersions = 16

// RetireSupersededAfter is the effective grace for superseded versions.
func (c *GrantPolicyConfig) RetireSupersededAfter() time.Duration {
	if c == nil || c.RetireSupersededAfterSeconds == nil {
		return DefaultRetireSupersededAfter
	}
	grace := time.Duration(*c.RetireSupersededAfterSeconds) * time.Second
	if grace < 0 {
		return 0
	}
	if grace > MaxRetireSupersededAfter {
		return MaxRetireSupersededAfter
	}
	return grace
}

// EffectiveDeliveryLimits resolves the delivery_limits block over the defaults.
func (c *GrantPolicyConfig) EffectiveDeliveryLimits() DeliveryLimits {
	limits := DefaultDeliveryLimits()
	if c == nil || c.DeliveryLimits == nil {
		return limits
	}
	if c.DeliveryLimits.OpenRatePerSecond > 0 {
		limits.OpenRatePerSecond = c.DeliveryLimits.OpenRatePerSecond
	}
	if c.DeliveryLimits.OpenBurst > 0 {
		limits.OpenBurst = c.DeliveryLimits.OpenBurst
	}
	return limits
}

// GrantPolicySourceBuiltIn and friends name where an effective policy came
// from. They are audit strings, printed verbatim in the boot ledger.
const (
	GrantPolicySourceBuiltIn       = "built-in-default"
	GrantPolicySourceConfigDefault = "grant-policy.json:default_policy"
	GrantPolicySourceCatalog       = "catalog.json:grant_policy"
	GrantPolicySourceLockdown      = "grant-policy.json:enforce_allowlist_only"
	grantPolicySourceRulePrefix    = "grant-policy.json:modules[" //  + match + "]"
)

// NormalizeGrantPolicy canonicalizes a declared policy. An empty value means
// "not declared" and is returned as "" so callers can fall through to the next
// source; an unknown value is an ERROR, never a silent downgrade.
func NormalizeGrantPolicy(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case "":
		return "", nil
	case GrantPolicyAllowlist, GrantPolicyOpen, GrantPolicyLinkKey:
		return normalized, nil
	default:
		return "", fmt.Errorf(
			"unknown grant policy %q (want %q, %q or %q)",
			value, GrantPolicyAllowlist, GrantPolicyOpen, GrantPolicyLinkKey,
		)
	}
}

// IsOpenGrantPolicy reports whether a policy grants to any identity that passes
// the licensing challenge.
func IsOpenGrantPolicy(policy string) bool {
	return policy == GrantPolicyOpen || policy == GrantPolicyLinkKey
}

// LoadGrantPolicyConfig reads grant-policy.json from a plugin root. A MISSING
// file is not an error and is not permissive: it yields the fail-closed
// built-in default. A PRESENT but malformed file IS an error — a policy file
// the operator meant to be read must never be silently ignored.
func LoadGrantPolicyConfig(rootPath string) (*GrantPolicyConfig, error) {
	root := strings.TrimSpace(rootPath)
	if root == "" {
		return &GrantPolicyConfig{}, nil
	}
	data, err := os.ReadFile(filepath.Join(root, GrantPolicyFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &GrantPolicyConfig{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", GrantPolicyFileName, err)
	}
	cfg := &GrantPolicyConfig{}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("decode %s: %w", GrantPolicyFileName, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", GrantPolicyFileName, err)
	}
	return cfg, nil
}

// Validate rejects unknown policy names and empty match patterns up front, so a
// typo in the policy file fails the boot loudly instead of resolving to
// something the operator did not write.
func (c *GrantPolicyConfig) Validate() error {
	if c == nil {
		return nil
	}
	if _, err := NormalizeGrantPolicy(c.DefaultPolicy); err != nil {
		return fmt.Errorf("default_policy: %w", err)
	}
	if limits := c.DeliveryLimits; limits != nil {
		if limits.OpenRatePerSecond < 0 {
			return fmt.Errorf("delivery_limits.open_rate_per_second must not be negative, got %v", limits.OpenRatePerSecond)
		}
		if limits.OpenBurst < 0 {
			return fmt.Errorf("delivery_limits.open_burst must not be negative, got %d", limits.OpenBurst)
		}
	}
	if grace := c.RetireSupersededAfterSeconds; grace != nil {
		if maxSeconds := int(MaxRetireSupersededAfter / time.Second); *grace < 0 || *grace > maxSeconds {
			return fmt.Errorf("retire_superseded_after_seconds must be between 0 and %d (two hours), got %d", maxSeconds, *grace)
		}
	}
	for i, rule := range c.Modules {
		if strings.TrimSpace(rule.Match) == "" {
			return fmt.Errorf("modules[%d]: match is required", i)
		}
		policy, err := NormalizeGrantPolicy(rule.Policy)
		if err != nil {
			return fmt.Errorf("modules[%d] (%s): %w", i, rule.Match, err)
		}
		if policy == "" {
			return fmt.Errorf("modules[%d] (%s): policy is required", i, rule.Match)
		}
		if rule.Pinned && policy != GrantPolicyAllowlist {
			return fmt.Errorf("modules[%d] (%s): only an %q rule may be pinned, got %q", i, rule.Match, GrantPolicyAllowlist, policy)
		}
		if rule.RetainPreviousVersions < 0 || rule.RetainPreviousVersions > MaxRetainPreviousVersions {
			return fmt.Errorf("modules[%d] (%s): retain_previous_versions must be between 0 and %d, got %d", i, rule.Match, MaxRetainPreviousVersions, rule.RetainPreviousVersions)
		}
	}
	if c.ComputeOffload != nil {
		policy := strings.ToLower(strings.TrimSpace(c.ComputeOffload.Policy))
		switch policy {
		case "", GrantPolicySubscription, GrantPolicyAllowlist, GrantPolicyOpen:
		default:
			return fmt.Errorf("compute_offload.policy: unknown policy %q", c.ComputeOffload.Policy)
		}
		for i, schema := range c.ComputeOffload.AllowedHydrationSchemas {
			canonical := sds.NormalizeSchemaFileName(schema)
			if canonical == "" || sds.ValidateSchemaName(canonical) != nil {
				return fmt.Errorf("compute_offload.allowed_hydration_schemas[%d]: invalid schema %q", i, schema)
			}
			if _, restricted := restrictedInternalSchemas[canonical]; restricted {
				return fmt.Errorf("compute_offload.allowed_hydration_schemas[%d]: restricted internal schema %q cannot be exposed", i, canonical)
			}
		}
	}
	for tier, rawPolicy := range c.THPTiers {
		if strings.TrimSpace(tier) == "" {
			return fmt.Errorf("thp_tiers: empty tier key")
		}
		policy := strings.ToLower(strings.TrimSpace(rawPolicy))
		switch policy {
		case GrantPolicyOpen, GrantPolicySubscription, GrantPolicyAllowlist:
		default:
			return fmt.Errorf("thp_tiers[%q]: unknown policy %q", tier, rawPolicy)
		}
	}
	return nil
}

// ComputeFallbackSignal returns the configured fallback header value when remote
// compute offload fails closed.
func (c *GrantPolicyConfig) ComputeFallbackSignal() string {
	if c != nil && c.ComputeOffload != nil {
		if signal := strings.TrimSpace(c.ComputeOffload.FallbackSignal); signal != "" {
			return signal
		}
	}
	return DefaultComputeFallbackSignal
}

// ResolveComputeOffloadAccess enforces fail-closed subscription gating for
// remote WASM compute offload.
func (c *GrantPolicyConfig) ResolveComputeOffloadAccess(ent *Entitlement, now time.Time) (bool, string) {
	if c == nil {
		return false, "compute offload grant policy unavailable"
	}
	policy := GrantPolicySubscription
	if c.ComputeOffload != nil {
		if p := strings.ToLower(strings.TrimSpace(c.ComputeOffload.Policy)); p != "" {
			policy = p
		}
	}
	if c.EnforceAllowlistOnly && policy == GrantPolicyOpen {
		policy = GrantPolicyAllowlist
	}
	switch policy {
	case GrantPolicyOpen:
		return true, "open"
	case GrantPolicySubscription, GrantPolicyAllowlist:
		if ent == nil {
			return false, "authentication and active subscription required"
		}
		if !ent.IsActive(now) {
			return false, "subscription entitlement is inactive or expired"
		}
		plan := strings.ToLower(strings.TrimSpace(ent.Plan))
		if plan == "" || plan == defaultPlan {
			return false, "paid subscription plan required"
		}
		var required []string
		if c.ComputeOffload != nil {
			required = c.ComputeOffload.RequiredPlans
		}
		if len(required) > 0 {
			for _, candidate := range required {
				if strings.EqualFold(strings.TrimSpace(candidate), plan) {
					return true, fmt.Sprintf("entitled (%s)", plan)
				}
			}
			return false, fmt.Sprintf("plan %q is not entitled for compute offload", ent.Plan)
		}
		if policy == GrantPolicyAllowlist {
			return false, "compute offload allowlist is empty"
		}
		return true, fmt.Sprintf("entitled (%s)", plan)
	default:
		return false, fmt.Sprintf("unknown compute offload policy %q", policy)
	}
}

// IsDeniedComputeModule reports whether moduleID is an internal/privileged
// module excluded from remote compute offload.
func (c *GrantPolicyConfig) IsDeniedComputeModule(moduleID string) bool {
	trimmed := strings.TrimSpace(moduleID)
	if trimmed == "" {
		return true
	}
	if _, denied := builtInDeniedComputeModules[strings.ToLower(trimmed)]; denied {
		return true
	}
	if c != nil && c.ComputeOffload != nil {
		for _, pattern := range c.ComputeOffload.DeniedModules {
			if matchModulePattern(pattern, trimmed) {
				return true
			}
		}
	}
	return false
}

// ResolveComputeModuleAccess enforces BOTH plan-level compute offload
// entitlement AND per-module grant-policy / allowed_xpubs authorization,
// while excluding internal modules such as "licensing".
func (c *GrantPolicyConfig) ResolveComputeModuleAccess(moduleID string, asset *PluginAsset, ent *Entitlement, now time.Time) (bool, string, error) {
	trimmedID := strings.TrimSpace(moduleID)
	if trimmedID == "" {
		return false, "", fmt.Errorf("%w: compute module ID is required", ErrModuleAccessDenied)
	}
	if c.IsDeniedComputeModule(trimmedID) {
		return false, "", fmt.Errorf("%w: module %q is internal and excluded from remote compute offload", ErrModuleAccessDenied, trimmedID)
	}
	if allowed, reason := c.ResolveComputeOffloadAccess(ent, now); !allowed {
		return false, "", errors.New(reason)
	}

	catalogPolicy := ""
	var allowedXpubs []string
	if asset != nil {
		catalogPolicy = asset.GrantPolicy
		allowedXpubs = asset.AllowedXpubs
	}
	resolved := c.Resolve(trimmedID, catalogPolicy)
	if IsOpenGrantPolicy(resolved.Policy) && len(allowedXpubs) > 0 {
		resolved.Policy = GrantPolicyAllowlist
	}

	if resolved.Policy == GrantPolicyOpen {
		return true, resolved.Source, nil
	}

	callerXPub := ""
	if ent != nil {
		callerXPub = strings.TrimSpace(ent.XPub)
	}
	if callerXPub != "" && resolved.Policy == GrantPolicyAllowlist {
		for _, xpub := range allowedXpubs {
			if strings.TrimSpace(xpub) == callerXPub {
				return true, resolved.Source, nil
			}
		}
	}
	return false, "", fmt.Errorf("%w: module %q requires explicit entitlement under policy %q", ErrModuleAccessDenied, trimmedID, resolved.Policy)
}

// IsHydrationAllowedSchema reports whether schemaName is permitted for
// store-backed TAB.SIZE == 0 input hydration during remote compute offload.
func (c *GrantPolicyConfig) IsHydrationAllowedSchema(schemaName string) (string, bool) {
	canonical := sds.NormalizeSchemaFileName(schemaName)
	if canonical == "" || sds.ValidateSchemaName(canonical) != nil {
		return "", false
	}
	if _, restricted := restrictedInternalSchemas[canonical]; restricted {
		return canonical, false
	}
	if sds.IsPublicReadSchema(canonical) {
		return canonical, true
	}
	if c != nil && c.ComputeOffload != nil {
		for _, allowed := range c.ComputeOffload.AllowedHydrationSchemas {
			if sds.NormalizeSchemaFileName(allowed) == canonical {
				return canonical, true
			}
		}
	}
	return canonical, false
}

// ResolveTHPAccess enforces tier-based access control for $THP records based on
// thp_tiers in grant-policy.json.
func (c *GrantPolicyConfig) ResolveTHPAccess(tier string, ent *Entitlement, now time.Time) (bool, string) {
	normalizedTier := strings.ToUpper(strings.TrimSpace(tier))
	if normalizedTier == "" {
		normalizedTier = "OPEN"
	}
	policy := ""
	if c != nil && len(c.THPTiers) > 0 {
		for k, v := range c.THPTiers {
			if strings.EqualFold(strings.TrimSpace(k), normalizedTier) {
				policy = strings.ToLower(strings.TrimSpace(v))
				break
			}
		}
	}
	if policy == "" {
		switch normalizedTier {
		case "OPEN":
			policy = GrantPolicyOpen
		case "COMMERCIAL":
			policy = GrantPolicySubscription
		case "GOVERNMENT":
			policy = GrantPolicyAllowlist
		default:
			return false, fmt.Sprintf("unknown access tier %q", tier)
		}
	}
	if c != nil && c.EnforceAllowlistOnly && policy == GrantPolicyOpen {
		policy = GrantPolicyAllowlist
	}
	switch policy {
	case GrantPolicyOpen:
		return true, "open"
	case GrantPolicySubscription:
		return c.ResolveComputeOffloadAccess(ent, now)
	case GrantPolicyAllowlist:
		if ent == nil || !ent.IsActive(now) {
			return false, fmt.Sprintf("%s tier requires an active entitled account", normalizedTier)
		}
		plan := strings.ToLower(strings.TrimSpace(ent.Plan))
		switch plan {
		case "government", "enterprise", "spaceedge":
			return true, fmt.Sprintf("allowlisted (%s)", plan)
		default:
			return false, fmt.Sprintf("%s tier requires restricted authorization", normalizedTier)
		}
	default:
		return false, fmt.Sprintf("unknown tier policy %q", policy)
	}
}

// ResolvedGrantPolicy is the effective policy for one module plus the audit
// trail that produced it.
type ResolvedGrantPolicy struct {
	ModuleID string
	Policy   string
	Source   string
	Note     string
	// Pinned is true when the policy came from a pinned rule.
	Pinned bool
}

// Resolve computes the effective policy for a module. Precedence, highest
// first:
//
//  1. enforce_allowlist_only — the operator lockdown switch.
//  2. the first matching rule in grant-policy.json, when it is pinned.
//  3. the module's own catalog entry (the publisher's declaration).
//  4. the first matching rule in grant-policy.json.
//  5. default_policy in grant-policy.json.
//  6. the built-in default, allowlist.
//
// The publisher outranks an unpinned rule on purpose: a publisher that declared
// a restriction must not be loosened by a wildcard someone else wrote. A pinned
// rule is the operator's floor for one module or family, so the publisher
// cannot loosen it either. The operator can still override everything at (1).
func (c *GrantPolicyConfig) Resolve(moduleID, catalogPolicy string) ResolvedGrantPolicy {
	resolved := ResolvedGrantPolicy{
		ModuleID: strings.TrimSpace(moduleID),
		Policy:   GrantPolicyAllowlist,
		Source:   GrantPolicySourceBuiltIn,
	}
	if c != nil && c.EnforceAllowlistOnly {
		resolved.Source = GrantPolicySourceLockdown
		return resolved
	}
	rule, policy, matched := c.firstRule(resolved.ModuleID)
	if matched && rule.Pinned {
		resolved.Policy = policy
		resolved.Source = grantPolicySourceRulePrefix + strings.TrimSpace(rule.Match) + "]"
		resolved.Note = strings.TrimSpace(rule.Note)
		resolved.Pinned = true
		return resolved
	}
	if declared, err := NormalizeGrantPolicy(catalogPolicy); err == nil && declared != "" {
		resolved.Policy = declared
		resolved.Source = GrantPolicySourceCatalog
		return resolved
	}
	if matched {
		resolved.Policy = policy
		resolved.Source = grantPolicySourceRulePrefix + strings.TrimSpace(rule.Match) + "]"
		resolved.Note = strings.TrimSpace(rule.Note)
		return resolved
	}
	if c != nil {
		if fallback, err := NormalizeGrantPolicy(c.DefaultPolicy); err == nil && fallback != "" {
			resolved.Policy = fallback
			resolved.Source = GrantPolicySourceConfigDefault
			return resolved
		}
	}
	return resolved
}

// RetainPreviousVersions reports how many superseded previous versions of
// moduleID stay persisted on disk and grantable alongside the current version
// (stack #2678). Unset or unmatched rules return 0.
func (c *GrantPolicyConfig) RetainPreviousVersions(moduleID string) int {
	if c == nil {
		return 0
	}
	rule, _, matched := c.firstRule(strings.TrimSpace(moduleID))
	if !matched || rule.RetainPreviousVersions <= 0 {
		return 0
	}
	if rule.RetainPreviousVersions > MaxRetainPreviousVersions {
		return MaxRetainPreviousVersions
	}
	return rule.RetainPreviousVersions
}

// AllowsOpenGrantArtifact reports whether static /artifacts/open-grant/ key
// export is permitted for moduleID. Returning false disables static open-grant
// artifact export while leaving interactive $LCH/$LPF/$LGR module-delivery
// handshakes unaffected for open modules.
func (c *GrantPolicyConfig) AllowsOpenGrantArtifact(moduleID string) bool {
	rule, _, matched := c.firstRule(strings.TrimSpace(moduleID))
	if matched && rule.OpenGrantArtifact != nil && !*rule.OpenGrantArtifact {
		return false
	}
	return true
}

// firstRule returns the first rule matching moduleID with a valid policy.
func (c *GrantPolicyConfig) firstRule(moduleID string) (GrantPolicyRule, string, bool) {
	if c == nil {
		return GrantPolicyRule{}, "", false
	}
	for _, rule := range c.Modules {
		if !matchModulePattern(rule.Match, moduleID) {
			continue
		}
		policy, err := NormalizeGrantPolicy(rule.Policy)
		if err != nil || policy == "" {
			continue
		}
		return rule, policy, true
	}
	return GrantPolicyRule{}, "", false
}

// CheckPublish rules on a publish or entitlement change before anything is
// written: every allowed_xpubs entry must be one the key server can match, and
// a module under a pinned rule must be published as that rule says, to named
// accounts. A refusal names the rule, so the publisher sees why.
func (c *GrantPolicyConfig) CheckPublish(moduleID, declaredPolicy string, allowedXpubs []string) error {
	for _, xpub := range allowedXpubs {
		if err := ValidateAllowedXpub(xpub); err != nil {
			return fmt.Errorf("module %q: %w", moduleID, err)
		}
	}
	resolved := c.Resolve(moduleID, declaredPolicy)
	if !resolved.Pinned {
		return nil
	}
	declared, err := NormalizeGrantPolicy(declaredPolicy)
	if err != nil {
		return err
	}
	if declared != "" && declared != resolved.Policy {
		return fmt.Errorf("module %q is pinned to %q by %s: refusing a publish that declares %q",
			moduleID, resolved.Policy, resolved.Source, declared)
	}
	if reason := pinnedAllowlistProblem(allowedXpubs); reason != "" {
		return fmt.Errorf("module %q is pinned to %q by %s: refusing %s",
			moduleID, resolved.Policy, resolved.Source, reason)
	}
	return nil
}

// pinnedAllowlistProblem says what a pinned allowlist cannot hold: nobody, or
// "*" (any account that proves a key, which anyone can mint).
func pinnedAllowlistProblem(allowedXpubs []string) string {
	if len(allowedXpubs) == 0 {
		return "an empty allowed_xpubs list (name the entitled account xpubs)"
	}
	for _, xpub := range allowedXpubs {
		if strings.TrimSpace(xpub) == AnyAccountXpub {
			return fmt.Sprintf("allowed_xpubs %q (any account); name the entitled account xpubs", AnyAccountXpub)
		}
	}
	return ""
}

// ValidateAllowedXpub accepts what the licensing key server can match: "*" or
// a checksum-valid BIP-32 extended public key ("xpub…", 82 bytes base58check,
// version 0x0488B21E). The key server compares the entry with the account xpub
// the requester's wallet proves, byte for byte, so anything else can never be
// granted and is refused here instead of being published to nobody.
func ValidateAllowedXpub(entry string) error {
	trimmed := strings.TrimSpace(entry)
	if trimmed == AnyAccountXpub {
		return nil
	}
	if isLowerHex(trimmed) && len(trimmed) == 64 {
		return fmt.Errorf("allowed_xpubs entry %s… is 64 hex characters, a 32-byte public key (an Ed25519 sign-in key), not an account xpub: "+
			"the key server matches the account xpub (\"xpub…\", 111 characters) the wallet proves; "+
			"the console's \"Copy account key\" gives it, and a node's /api/accounts lists it beside the sign-in key", trimmed[:8])
	}
	decoded, err := base58.Decode(trimmed)
	if err != nil || len(decoded) != 82 {
		return fmt.Errorf("allowed_xpubs entry %q is not an account xpub (\"xpub…\", base58check, 82 bytes) or %q", XpubFingerprint(trimmed), AnyAccountXpub)
	}
	body, checksum := decoded[:78], decoded[78:]
	first := sha256.Sum256(body)
	second := sha256.Sum256(first[:])
	if !bytes.Equal(checksum, second[:4]) || binary.BigEndian.Uint32(body[:4]) != xpubMainnetPublicVersion {
		return fmt.Errorf("allowed_xpubs entry %q is not a checksum-valid mainnet account xpub", XpubFingerprint(trimmed))
	}
	return nil
}

// xpubMainnetPublicVersion is the BIP-32 version of a mainnet "xpub…" key.
const xpubMainnetPublicVersion uint32 = 0x0488B21E

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range strings.ToLower(s) {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// matchModulePattern implements exact match plus a single trailing "*".
func matchModulePattern(pattern, moduleID string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || moduleID == "" {
		return false
	}
	if p == "*" {
		return true
	}
	if strings.HasSuffix(p, "*") {
		return strings.HasPrefix(moduleID, strings.TrimSuffix(p, "*"))
	}
	return p == moduleID
}

// PublicationDecision is the host's admit-point ruling for one module: whether
// its content key is provisioned into the licensing runtime at all, and under
// which policy the runtime will then decide individual grants.
type PublicationDecision struct {
	ResolvedGrantPolicy

	// Publish is false when the host refuses to provision the module. A
	// refused module's content key never enters guest memory, so the key
	// server cannot issue a grant for it under any circumstances — it
	// answers module_not_found, which is a refusal distinguishable from a
	// transport failure.
	Publish bool

	// AllowedXpubCount is the size of the allowlist that will be published.
	AllowedXpubCount int

	// Reason explains a refusal, or records a narrowing, in operator terms.
	Reason string
}

// EvaluatePublication rules on one catalog asset.
//
//	allowlist + non-empty list -> publish; the key server enforces membership
//	                              and the cross-curve EPM binding at proof time
//	allowlist + EMPTY list     -> REFUSE; nothing to enforce against, so the
//	                              only fail-closed answer is to publish nothing
//	open / link-key            -> publish with an empty allowlist; any
//	                              challenge-passing identity may be granted
//	open / link-key + a list   -> NARROWED to allowlist; a declared list is a
//	                              restriction and the restriction wins
func EvaluatePublication(asset *PluginAsset, cfg *GrantPolicyConfig) PublicationDecision {
	decision := PublicationDecision{}
	if asset == nil {
		decision.Policy = GrantPolicyAllowlist
		decision.Source = GrantPolicySourceBuiltIn
		decision.Reason = "no asset"
		return decision
	}
	decision.ResolvedGrantPolicy = cfg.Resolve(asset.ID, asset.GrantPolicy)
	decision.AllowedXpubCount = len(asset.AllowedXpubs)

	if IsOpenGrantPolicy(decision.Policy) && decision.AllowedXpubCount > 0 {
		decision.Reason = fmt.Sprintf(
			"policy %q was NARROWED to %q: the module declares %d allowed xpub(s), and a declared allowlist is a restriction",
			decision.Policy, GrantPolicyAllowlist, decision.AllowedXpubCount,
		)
		decision.Policy = GrantPolicyAllowlist
	}

	if IsOpenGrantPolicy(decision.Policy) {
		decision.Publish = true
		return decision
	}
	if decision.Pinned {
		if reason := pinnedAllowlistProblem(asset.AllowedXpubs); reason != "" {
			decision.Publish = false
			decision.Reason = fmt.Sprintf("pinned to %q by %s: REFUSING %s, so no grant can be issued for this module",
				decision.Policy, decision.Source, reason)
			return decision
		}
	}
	if decision.AllowedXpubCount == 0 {
		decision.Publish = false
		decision.Reason = fmt.Sprintf(
			"grant policy %q (from %s) with an EMPTY allowed_xpubs list: REFUSING to provision the content key, so no grant can be issued for this module. "+
				"Fix by entitling identities (`spacedatanetwork plugins entitle --module <id> --xpub <xpub>`, or catalog.json allowed_xpubs) "+
				"or, if this module really is unrestricted, declare it explicitly (%s \"modules\": [{\"match\": %q, \"policy\": %q}])",
			decision.Policy, decision.Source, GrantPolicyFileName, asset.ID, GrantPolicyOpen,
		)
		return decision
	}
	decision.Publish = true
	return decision
}

// XpubFingerprint is the ONLY form an xpub takes in a log line: the first 8
// bytes of its SHA-256, hex, prefixed. Raw xpubs are wallet-linkable across
// every module a party ever requests, so they never reach the audit log. The
// "*" entry (any signed-in account) names nobody and prints as itself.
func XpubFingerprint(xpub string) string {
	trimmed := strings.TrimSpace(xpub)
	if trimmed == "" {
		return "xpub:none"
	}
	if trimmed == AnyAccountXpub {
		return "xpub:" + AnyAccountXpub
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "xpub:" + hex.EncodeToString(sum[:8])
}

// AnyAccountXpub is the allowed_xpubs entry the key server reads as "any
// account that proves its key".
const AnyAccountXpub = "*"

func xpubFingerprints(xpubs []string) []string {
	if len(xpubs) == 0 {
		return nil
	}
	out := make([]string, 0, len(xpubs))
	for _, xpub := range xpubs {
		out = append(out, XpubFingerprint(xpub))
	}
	return out
}
