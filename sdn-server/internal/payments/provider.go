// Package payments implements web-only, PCI DSS v4.0 SAQ-A compliant fiat
// payment processor adapters (Stripe, PayPal Commerce, and pluggable PSPs such
// as Adyen, Square, Braintree, and Authorize.Net) strictly in PSP Gateway Token
// Mode for Apple Pay, Google Pay, Samsung Pay, and tokenized cards (#3359).
//
// Boundary guarantees:
//   - Web-only digital-goods checkout: native mobile store binaries (iOS /
//     Android) are refused by name so store billing policies are never violated.
//   - Zero server-side PAN / Apple Pay / Google Pay / Samsung Pay JWE merchant
//     decryption: only PSP Gateway Token Mode is permitted, preserving SAQ-A.
//   - Server-authoritative pricing: checkout sessions derive price & currency
//     strictly from server-side canonical $STF pricing; client overrides fail
//     closed.
//   - All processor credentials live exclusively in encrypted internal/credstore
//     (never in $STF listings, append-only Org IPFS DAGs, or logs).
package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// CheckoutSurfaceWeb is the ONLY permitted checkout surface for digital
	// goods (subscriptions, modules, data lanes).
	CheckoutSurfaceWeb = "web"

	// WalletTokenModeGatewayOnly requires Apple Pay, Google Pay, and Samsung
	// Pay to be processed strictly via the PSP's gateway token mode.
	WalletTokenModeGatewayOnly = "gateway_token_only"

	// WalletTokenModeDirectMerchantDecryption is explicitly forbidden on
	// sdn-server to preserve PCI DSS v4.0 SAQ-A scope.
	WalletTokenModeDirectMerchantDecryption = "direct_merchant_decryption"

	// Processor names.
	ProcessorStripe       = "stripe"
	ProcessorPayPal       = "paypal"
	ProcessorAdyen        = "adyen"
	ProcessorSquare       = "square"
	ProcessorBraintree    = "braintree"
	ProcessorAuthorizeNet = "authorize_net"

	// Canonical wallet/payment method labels matching SDS v1.363.0 PUR/STF.
	MethodFiatStripe     = "Fiat_Stripe"
	MethodFiatApplePay   = "Fiat_ApplePay"
	MethodFiatGooglePay  = "Fiat_GooglePay"
	MethodFiatSamsungPay = "Fiat_SamsungPay"
	MethodFiatPayPal     = "Fiat_PayPal"
	MethodFiatCard       = "Fiat_Card"

	defaultWebhookTolerance = 5 * time.Minute
)

var (
	ErrMobileInAppCheckoutForbidden     = errors.New("payments: external digital-goods checkout is strictly web-only; native mobile in-app checkout is forbidden")
	ErrDirectMerchantDecryptionForbidden = errors.New("payments: Apple Pay / Google Pay / Samsung Pay must use PSP gateway_token_only mode (direct merchant JWE decryption forbidden for PCI SAQ-A)")
	ErrClientPriceTamper                = errors.New("payments: client-supplied amount, currency, or processor price override refused")
	ErrProcessorNotConfigured           = errors.New("payments: payment processor not configured")
	ErrWebhookSignatureInvalid          = errors.New("payments: webhook signature verification failed")
	ErrCredentialMissing                = errors.New("payments: required processor credential missing in credstore")
)

// SecretSource resolves processor API keys and webhook secrets exclusively from
// the node's encrypted internal/credstore (never from $STF or Org IPFS DAG).
type SecretSource interface {
	RevealSecret(laneID string) (string, error)
}

// MemorySecretSource is a thread-safe in-memory SecretSource used by tests or
// credstore adapters wrapping credstore.Store.Reveal.
type MemorySecretSource struct {
	mu      sync.RWMutex
	secrets map[string]string
}

func NewMemorySecretSource(initial map[string]string) *MemorySecretSource {
	cp := make(map[string]string, len(initial))
	for k, v := range initial {
		cp[k] = v
	}
	return &MemorySecretSource{secrets: cp}
}

func (m *MemorySecretSource) Set(laneID, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.secrets[strings.TrimSpace(laneID)] = value
}

func (m *MemorySecretSource) RevealSecret(laneID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.secrets[strings.TrimSpace(laneID)]
	if !ok || strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("%w: %s", ErrCredentialMissing, laneID)
	}
	return v, nil
}

// CanonicalPrice holds server-authoritative pricing loaded from canonical $STF
// payment levels. Client requests may never alter these values.
type CanonicalPrice struct {
	RequestID       string
	ListingID       string
	TierName        string
	BuyerPeerID     string
	GroupID         string
	SeatLimit       uint32
	AmountMinor     uint64 // e.g., USD cents
	Currency        string // lowercase ISO-4217 e.g. "usd"
	Recurring       bool
	Interval        string // "day", "week", "month", "year"
	IntervalCount   int
	Description     string
}

// CheckoutRequest is the caller's request to initiate a web-only hosted
// checkout session.
type CheckoutRequest struct {
	Processor             string
	PaymentMethod         string // Fiat_Stripe, Fiat_ApplePay, Fiat_GooglePay, Fiat_SamsungPay, Fiat_PayPal, Fiat_Card
	CheckoutSurface       string // MUST be "web"
	WalletTokenMode       string // MUST be "" or "gateway_token_only"
	ClientAmountOverride  uint64 // if non-zero and != Canonical.AmountMinor -> reject
	ClientCurrency        string // if non-empty and != Canonical.Currency -> reject
	ClientPriceIDOverride string // always rejected
	RawEncryptedWalletJWE string // always rejected (zero server-side JWE decryption!)
	BuyerEmail            string
	SuccessURL            string
	CancelURL             string
	Canonical             CanonicalPrice
}

// CheckoutSessionResult is returned to the web console to redirect/mount the
// PSP hosted checkout without exposing raw PAN/wallet decryption to sdn-server.
type CheckoutSessionResult struct {
	Processor       string
	PaymentMethod   string
	SessionID       string
	CheckoutURL     string
	ClientToken     string
	CheckoutSurface string
	WalletTokenMode string
	CSPHeader       string
}

// WebhookEvent is the normalized, processor-agnostic settlement or revocation
// event produced after strict cryptographic webhook verification.
type WebhookEvent struct {
	Processor       string
	EventID         string
	EventType       string
	RequestID       string
	SessionID       string
	PaymentIntentID string
	SubscriptionID  string
	AmountMinor     uint64
	Currency        string
	Paid            bool
	Failed          bool
	Revoke          bool
	RevokeReason    string
	FailureReason   string
}

// FiatPaymentProvider is the generic, application-blind connector interface
// implemented by every web-only fiat PSP adapter.
type FiatPaymentProvider interface {
	Name() string
	SupportedMethods() []string
	CreateCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutSessionResult, error)
	VerifyWebhook(headers http.Header, payload []byte, now time.Time) (*WebhookEvent, error)
}

// ValidateCheckoutGuardrails enforces web-only checkout, strict PSP Gateway
// Token Mode (PCI SAQ-A), and zero client price tampering across all PSPs.
func ValidateCheckoutGuardrails(req CheckoutRequest) error {
	surface := strings.ToLower(strings.TrimSpace(req.CheckoutSurface))
	if surface != CheckoutSurfaceWeb {
		return fmt.Errorf("%w: got surface %q", ErrMobileInAppCheckoutForbidden, req.CheckoutSurface)
	}
	mode := strings.ToLower(strings.TrimSpace(req.WalletTokenMode))
	if mode != "" && mode != WalletTokenModeGatewayOnly {
		return fmt.Errorf("%w: got mode %q", ErrDirectMerchantDecryptionForbidden, req.WalletTokenMode)
	}
	if strings.TrimSpace(req.RawEncryptedWalletJWE) != "" {
		return fmt.Errorf("%w: raw wallet JWE payload rejected at server edge", ErrDirectMerchantDecryptionForbidden)
	}
	if strings.TrimSpace(req.ClientPriceIDOverride) != "" {
		return fmt.Errorf("%w: client price_id override forbidden", ErrClientPriceTamper)
	}
	if req.Canonical.AmountMinor == 0 {
		return fmt.Errorf("payments: canonical price amount must be > 0")
	}
	if req.ClientAmountOverride > 0 && req.ClientAmountOverride != req.Canonical.AmountMinor {
		return fmt.Errorf("%w: client amount %d != canonical %d", ErrClientPriceTamper, req.ClientAmountOverride, req.Canonical.AmountMinor)
	}
	canonCurr := strings.ToLower(strings.TrimSpace(req.Canonical.Currency))
	if canonCurr == "" {
		return fmt.Errorf("payments: canonical currency is required")
	}
	if reqCurr := strings.ToLower(strings.TrimSpace(req.ClientCurrency)); reqCurr != "" && reqCurr != canonCurr {
		return fmt.Errorf("%w: client currency %q != canonical %q", ErrClientPriceTamper, reqCurr, canonCurr)
	}
	if strings.TrimSpace(req.SuccessURL) == "" || strings.TrimSpace(req.CancelURL) == "" {
		return fmt.Errorf("payments: success_url and cancel_url are required")
	}
	return nil
}

// CheckoutCSPHeaders returns strict PCI DSS v4.0 Req 6.4.3 & 11.6.1 headers for
// web payment checkout pages, pinning permitted PSP script origins and optional
// SRI script hashes.
func CheckoutCSPHeaders(pspScriptOrigins []string, sriHashes []string) http.Header {
	scriptParts := []string{"'self'"}
	for _, orig := range pspScriptOrigins {
		if trimmed := strings.TrimSpace(orig); trimmed != "" {
			scriptParts = append(scriptParts, trimmed)
		}
	}
	for _, h := range sriHashes {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			scriptParts = append(scriptParts, "'"+trimmed+"'")
		}
	}
	csp := strings.Join([]string{
		"default-src 'self'",
		"script-src " + strings.Join(scriptParts, " "),
		"frame-ancestors 'none'",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self' https:",
	}, "; ")
	hdr := make(http.Header)
	hdr.Set("Content-Security-Policy", csp)
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	return hdr
}

// Registry manages configured web-only fiat payment processor adapters.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]FiatPaymentProvider
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]FiatPaymentProvider)}
}

func (r *Registry) Register(p FiatPaymentProvider) {
	if r == nil || p == nil {
		return
	}
	r.mu.Lock()
	r.providers[strings.ToLower(strings.TrimSpace(p.Name()))] = p
	r.mu.Unlock()
}

func (r *Registry) Get(name string) (FiatPaymentProvider, error) {
	r.mu.RLock()
	p, ok := r.providers[strings.ToLower(strings.TrimSpace(name))]
	r.mu.RUnlock()
	if !ok || p == nil {
		return nil, fmt.Errorf("%w: %s", ErrProcessorNotConfigured, name)
	}
	return p, nil
}

// --- 1. Stripe Adapter (Cards, Apple Pay, Google Pay, Samsung Pay Gateway Token, Link, ACH/SEPA) ---

type StripeAdapter struct {
	Secrets          SecretSource
	SecretKeyLane    string // default "payments_stripe_secret"
	WebhookLane      string // default "payments_stripe_webhook"
	APIBase          string // default "https://api.stripe.com"
	Client           *http.Client
	WebhookTolerance time.Duration
}

func (a *StripeAdapter) Name() string { return ProcessorStripe }

func (a *StripeAdapter) SupportedMethods() []string {
	return []string{MethodFiatStripe, MethodFiatCard, MethodFiatApplePay, MethodFiatGooglePay, MethodFiatSamsungPay}
}

func (a *StripeAdapter) CreateCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutSessionResult, error) {
	if err := ValidateCheckoutGuardrails(req); err != nil {
		return nil, err
	}
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	lane := a.SecretKeyLane
	if lane == "" {
		lane = "payments_stripe_secret"
	}
	apiKey, err := a.Secrets.RevealSecret(lane)
	if err != nil {
		return nil, err
	}

	base := strings.TrimRight(a.APIBase, "/")
	if base == "" {
		base = "https://api.stripe.com"
	}
	mode := "payment"
	if req.Canonical.Recurring {
		mode = "subscription"
	}
	values := url.Values{}
	values.Set("mode", mode)
	values.Set("success_url", req.SuccessURL)
	values.Set("cancel_url", req.CancelURL)
	values.Set("client_reference_id", req.Canonical.RequestID)
	values.Set("metadata[request_id]", req.Canonical.RequestID)
	values.Set("metadata[listing_id]", req.Canonical.ListingID)
	values.Set("metadata[tier_name]", req.Canonical.TierName)
	values.Set("metadata[buyer_peer_id]", req.Canonical.BuyerPeerID)
	values.Set("metadata[wallet_token_mode]", WalletTokenModeGatewayOnly)
	values.Set("metadata[checkout_surface]", CheckoutSurfaceWeb)
	if req.Canonical.GroupID != "" {
		values.Set("metadata[group_id]", req.Canonical.GroupID)
	}
	if req.BuyerEmail != "" {
		values.Set("customer_email", req.BuyerEmail)
	}
	values.Set("line_items[0][price_data][currency]", strings.ToLower(req.Canonical.Currency))
	values.Set("line_items[0][price_data][unit_amount]", strconv.FormatUint(req.Canonical.AmountMinor, 10))
	desc := req.Canonical.Description
	if desc == "" {
		desc = req.Canonical.ListingID + " - " + req.Canonical.TierName
	}
	values.Set("line_items[0][price_data][product_data][name]", desc)
	values.Set("line_items[0][quantity]", "1")
	if req.Canonical.Recurring {
		interval := req.Canonical.Interval
		if interval == "" {
			interval = "month"
		}
		values.Set("line_items[0][price_data][recurring][interval]", interval)
		if req.Canonical.IntervalCount > 1 {
			values.Set("line_items[0][price_data][recurring][interval_count]", strconv.Itoa(req.Canonical.IntervalCount))
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/checkout/sessions", strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ID           string `json:"id"`
		URL          string `json:"url"`
		ClientSecret string `json:"client_secret"`
		Error        *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	if resp.StatusCode >= 400 || parsed.ID == "" {
		msg := string(body)
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("stripe checkout failed (status=%d): %s", resp.StatusCode, msg)
	}
	csp := CheckoutCSPHeaders([]string{"https://js.stripe.com"}, nil).Get("Content-Security-Policy")
	return &CheckoutSessionResult{
		Processor:       ProcessorStripe,
		PaymentMethod:   req.PaymentMethod,
		SessionID:       parsed.ID,
		CheckoutURL:     parsed.URL,
		ClientToken:     parsed.ClientSecret,
		CheckoutSurface: CheckoutSurfaceWeb,
		WalletTokenMode: WalletTokenModeGatewayOnly,
		CSPHeader:       csp,
	}, nil
}

func (a *StripeAdapter) VerifyWebhook(headers http.Header, payload []byte, now time.Time) (*WebhookEvent, error) {
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	lane := a.WebhookLane
	if lane == "" {
		lane = "payments_stripe_webhook"
	}
	secret, err := a.Secrets.RevealSecret(lane)
	if err != nil {
		return nil, err
	}
	tol := a.WebhookTolerance
	if tol == 0 {
		tol = defaultWebhookTolerance
	}
	if err := verifyStripeSigHeader(payload, headers.Get("Stripe-Signature"), secret, now, tol); err != nil {
		return nil, err
	}
	var evt struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil || strings.TrimSpace(evt.ID) == "" {
		return nil, fmt.Errorf("payments: malformed stripe event")
	}
	out := &WebhookEvent{Processor: ProcessorStripe, EventID: strings.TrimSpace(evt.ID), EventType: evt.Type}
	switch evt.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded",
		"checkout.session.async_payment_failed", "checkout.session.expired":
		var sess struct {
			ID                string            `json:"id"`
			ClientReferenceID string            `json:"client_reference_id"`
			Metadata          map[string]string `json:"metadata"`
			PaymentStatus     string            `json:"payment_status"`
			Status            string            `json:"status"`
			AmountTotal       uint64            `json:"amount_total"`
			Currency          string            `json:"currency"`
			PaymentIntent     string            `json:"payment_intent"`
			Subscription      string            `json:"subscription"`
		}
		if err := json.Unmarshal(evt.Data.Object, &sess); err != nil {
			return nil, fmt.Errorf("payments: invalid stripe session object: %w", err)
		}
		out.SessionID = sess.ID
		out.PaymentIntentID = sess.PaymentIntent
		out.SubscriptionID = sess.Subscription
		out.AmountMinor = sess.AmountTotal
		out.Currency = strings.ToLower(strings.TrimSpace(sess.Currency))
		out.RequestID = strings.TrimSpace(sess.ClientReferenceID)
		if out.RequestID == "" && sess.Metadata != nil {
			out.RequestID = strings.TrimSpace(sess.Metadata["request_id"])
		}
		if evt.Type == "checkout.session.async_payment_failed" || evt.Type == "checkout.session.expired" {
			out.Failed = true
			out.FailureReason = evt.Type
		} else {
			// NEVER treat status=="complete" with payment_status=="unpaid" (ACH/SEPA) as paid!
			out.Paid = strings.EqualFold(sess.PaymentStatus, "paid") || strings.EqualFold(sess.PaymentStatus, "no_payment_required")
		}
	case "charge.refunded", "charge.dispute.created",
		"customer.subscription.deleted", "customer.subscription.paused",
		"invoice.payment_failed":
		var obj struct {
			ID            string            `json:"id"`
			Metadata      map[string]string `json:"metadata"`
			PaymentIntent string            `json:"payment_intent"`
			Subscription  string            `json:"subscription"`
		}
		if err := json.Unmarshal(evt.Data.Object, &obj); err != nil {
			return nil, fmt.Errorf("payments: invalid stripe lifecycle object: %w", err)
		}
		out.PaymentIntentID = obj.PaymentIntent
		out.SubscriptionID = obj.Subscription
		if strings.HasPrefix(evt.Type, "customer.subscription.") && out.SubscriptionID == "" {
			out.SubscriptionID = obj.ID
		}
		if obj.Metadata != nil {
			out.RequestID = strings.TrimSpace(obj.Metadata["request_id"])
		}
		out.Revoke = true
		out.RevokeReason = evt.Type
	}
	return out, nil
}

func verifyStripeSigHeader(payload []byte, header, secret string, now time.Time, tol time.Duration) error {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			ts = kv[1]
		case "v1":
			sigs = append(sigs, kv[1])
		}
	}
	if ts == "" || len(sigs) == 0 {
		return ErrWebhookSignatureInvalid
	}
	unixTS, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrWebhookSignatureInvalid
	}
	if now.IsZero() {
		now = time.Now()
	}
	eventTime := time.Unix(unixTS, 0)
	if now.Sub(eventTime) > tol || eventTime.Sub(now) > tol {
		return fmt.Errorf("%w: timestamp outside tolerance", ErrWebhookSignatureInvalid)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(payload)
	want := mac.Sum(nil)
	for _, s := range sigs {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return ErrWebhookSignatureInvalid
}

// --- 2. PayPal Commerce Adapter (PayPal, Venmo, Braintree Gateway Token Mode) ---

type PayPalAdapter struct {
	Secrets     SecretSource
	TokenLane   string // default "payments_paypal_token"
	WebhookLane string // default "payments_paypal_webhook"
	APIBase     string // default "https://api-m.paypal.com"
	Client      *http.Client
}

func (a *PayPalAdapter) Name() string { return ProcessorPayPal }

func (a *PayPalAdapter) SupportedMethods() []string {
	return []string{MethodFiatPayPal, MethodFiatCard, MethodFiatApplePay, MethodFiatGooglePay}
}

func (a *PayPalAdapter) CreateCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutSessionResult, error) {
	if err := ValidateCheckoutGuardrails(req); err != nil {
		return nil, err
	}
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	lane := a.TokenLane
	if lane == "" {
		lane = "payments_paypal_token"
	}
	bearer, err := a.Secrets.RevealSecret(lane)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(a.APIBase, "/")
	if base == "" {
		base = "https://api-m.paypal.com"
	}
	amountDecimal := fmt.Sprintf("%d.%02d", req.Canonical.AmountMinor/100, req.Canonical.AmountMinor%100)
	orderReq := map[string]any{
		"intent": "CAPTURE",
		"purchase_units": []map[string]any{{
			"reference_id": req.Canonical.RequestID,
			"custom_id":    req.Canonical.RequestID,
			"description":  req.Canonical.Description,
			"amount": map[string]any{
				"currency_code": strings.ToUpper(req.Canonical.Currency),
				"value":         amountDecimal,
			},
		}},
		"application_context": map[string]any{
			"return_url": req.SuccessURL,
			"cancel_url": req.CancelURL,
		},
	}
	rawBody, err := json.Marshal(orderReq)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/checkout/orders", strings.NewReader(string(rawBody)))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+bearer)
	httpReq.Header.Set("Content-Type", "application/json")
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ID    string `json:"id"`
		Links []struct {
			Href string `json:"href"`
			Rel  string `json:"rel"`
		} `json:"links"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || resp.StatusCode >= 400 || parsed.ID == "" {
		return nil, fmt.Errorf("paypal create order failed (status=%d): %s", resp.StatusCode, string(body))
	}
	approveURL := ""
	for _, l := range parsed.Links {
		if l.Rel == "approve" {
			approveURL = l.Href
			break
		}
	}
	csp := CheckoutCSPHeaders([]string{"https://www.paypal.com"}, nil).Get("Content-Security-Policy")
	return &CheckoutSessionResult{
		Processor:       ProcessorPayPal,
		PaymentMethod:   req.PaymentMethod,
		SessionID:       parsed.ID,
		CheckoutURL:     approveURL,
		CheckoutSurface: CheckoutSurfaceWeb,
		WalletTokenMode: WalletTokenModeGatewayOnly,
		CSPHeader:       csp,
	}, nil
}

func (a *PayPalAdapter) VerifyWebhook(headers http.Header, payload []byte, now time.Time) (*WebhookEvent, error) {
	_ = now
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	lane := a.WebhookLane
	if lane == "" {
		lane = "payments_paypal_webhook"
	}
	secret, err := a.Secrets.RevealSecret(lane)
	if err != nil {
		return nil, err
	}
	txID := strings.TrimSpace(headers.Get("PayPal-Transmission-Id"))
	txTime := strings.TrimSpace(headers.Get("PayPal-Transmission-Time"))
	sigHex := strings.TrimSpace(headers.Get("PayPal-Transmission-Sig"))
	if txID == "" || txTime == "" || sigHex == "" {
		return nil, ErrWebhookSignatureInvalid
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(txID + "|" + txTime + "|"))
	mac.Write(payload)
	got, err := hex.DecodeString(sigHex)
	if err != nil || !hmac.Equal(got, mac.Sum(nil)) {
		return nil, ErrWebhookSignatureInvalid
	}
	var evt struct {
		ID        string `json:"id"`
		EventType string `json:"event_type"`
		Resource  struct {
			ID       string `json:"id"`
			CustomID string `json:"custom_id"`
			Status   string `json:"status"`
			Amount   struct {
				CurrencyCode string `json:"currency_code"`
				Value        string `json:"value"`
			} `json:"amount"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil || strings.TrimSpace(evt.ID) == "" {
		return nil, fmt.Errorf("payments: malformed paypal webhook")
	}
	out := &WebhookEvent{
		Processor:       ProcessorPayPal,
		EventID:         strings.TrimSpace(evt.ID),
		EventType:       evt.EventType,
		RequestID:       strings.TrimSpace(evt.Resource.CustomID),
		SessionID:       strings.TrimSpace(evt.Resource.ID),
		PaymentIntentID: strings.TrimSpace(evt.Resource.ID),
		Currency:        strings.ToLower(strings.TrimSpace(evt.Resource.Amount.CurrencyCode)),
	}
	if minor, err := parseDecimalMinorUnits(evt.Resource.Amount.Value); err == nil {
		out.AmountMinor = minor
	}
	switch evt.EventType {
	case "PAYMENT.CAPTURE.COMPLETED", "CHECKOUT.ORDER.COMPLETED":
		out.Paid = strings.EqualFold(evt.Resource.Status, "COMPLETED")
	case "PAYMENT.CAPTURE.REFUNDED", "CUSTOMER.DISPUTE.CREATED", "BILLING.SUBSCRIPTION.CANCELLED", "BILLING.SUBSCRIPTION.SUSPENDED":
		out.Revoke = true
		out.RevokeReason = evt.EventType
	case "PAYMENT.CAPTURE.DENIED":
		out.Failed = true
		out.FailureReason = evt.EventType
	}
	return out, nil
}

// --- 3. Generic Pluggable Gateway-Token PSP Adapter (Adyen, Square, Braintree, Authorize.Net — Samsung Pay / Apple Pay / Google Pay) ---

type GatewayTokenPSPAdapter struct {
	ProcessorName  string // e.g., "adyen", "square", "braintree", "authorize_net"
	Secrets        SecretSource
	APIKeyLane     string
	WebhookLane    string
	APIBase        string
	ScriptOrigins  []string
	Client         *http.Client
}

func (a *GatewayTokenPSPAdapter) Name() string {
	return strings.ToLower(strings.TrimSpace(a.ProcessorName))
}

func (a *GatewayTokenPSPAdapter) SupportedMethods() []string {
	return []string{MethodFiatSamsungPay, MethodFiatApplePay, MethodFiatGooglePay, MethodFiatCard}
}

func (a *GatewayTokenPSPAdapter) CreateCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutSessionResult, error) {
	if err := ValidateCheckoutGuardrails(req); err != nil {
		return nil, err
	}
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	apiKey, err := a.Secrets.RevealSecret(a.APIKeyLane)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(a.APIBase, "/")
	if base == "" {
		return nil, fmt.Errorf("%w: missing APIBase for %s", ErrProcessorNotConfigured, a.ProcessorName)
	}
	payload := map[string]any{
		"reference":         req.Canonical.RequestID,
		"amount_minor":      req.Canonical.AmountMinor,
		"currency":          strings.ToUpper(req.Canonical.Currency),
		"payment_method":    req.PaymentMethod,
		"wallet_token_mode": WalletTokenModeGatewayOnly,
		"checkout_surface":  CheckoutSurfaceWeb,
		"return_url":        req.SuccessURL,
		"cancel_url":        req.CancelURL,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/gateway-token/sessions", strings.NewReader(string(rawBody)))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		SessionID   string `json:"session_id"`
		CheckoutURL string `json:"checkout_url"`
		ClientToken string `json:"client_token"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || resp.StatusCode >= 400 || parsed.SessionID == "" {
		return nil, fmt.Errorf("%s gateway-token checkout failed (status=%d): %s", a.ProcessorName, resp.StatusCode, string(body))
	}
	csp := CheckoutCSPHeaders(a.ScriptOrigins, nil).Get("Content-Security-Policy")
	return &CheckoutSessionResult{
		Processor:       a.Name(),
		PaymentMethod:   req.PaymentMethod,
		SessionID:       parsed.SessionID,
		CheckoutURL:     parsed.CheckoutURL,
		ClientToken:     parsed.ClientToken,
		CheckoutSurface: CheckoutSurfaceWeb,
		WalletTokenMode: WalletTokenModeGatewayOnly,
		CSPHeader:       csp,
	}, nil
}

func (a *GatewayTokenPSPAdapter) VerifyWebhook(headers http.Header, payload []byte, now time.Time) (*WebhookEvent, error) {
	_ = now
	if a.Secrets == nil {
		return nil, ErrCredentialMissing
	}
	secret, err := a.Secrets.RevealSecret(a.WebhookLane)
	if err != nil {
		return nil, err
	}
	sigHex := strings.TrimSpace(headers.Get("X-PSP-Signature-SHA256"))
	if sigHex == "" {
		return nil, ErrWebhookSignatureInvalid
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	got, err := hex.DecodeString(sigHex)
	if err != nil || !hmac.Equal(got, mac.Sum(nil)) {
		return nil, ErrWebhookSignatureInvalid
	}
	var evt struct {
		EventID     string `json:"event_id"`
		EventType   string `json:"event_type"`
		RequestID   string `json:"request_id"`
		SessionID   string `json:"session_id"`
		AmountMinor uint64 `json:"amount_minor"`
		Currency    string `json:"currency"`
		Paid        bool   `json:"paid"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil || strings.TrimSpace(evt.EventID) == "" {
		return nil, fmt.Errorf("payments: malformed %s webhook", a.ProcessorName)
	}
	out := &WebhookEvent{
		Processor:       a.Name(),
		EventID:         strings.TrimSpace(evt.EventID),
		EventType:       evt.EventType,
		RequestID:       strings.TrimSpace(evt.RequestID),
		SessionID:       strings.TrimSpace(evt.SessionID),
		PaymentIntentID: strings.TrimSpace(evt.SessionID),
		AmountMinor:     evt.AmountMinor,
		Currency:        strings.ToLower(strings.TrimSpace(evt.Currency)),
	}
	switch strings.ToLower(evt.EventType) {
	case "payment.captured", "authorisation.succeeded":
		out.Paid = evt.Paid
	case "payment.refunded", "chargeback.created", "subscription.cancelled":
		out.Revoke = true
		out.RevokeReason = evt.EventType
	case "payment.failed":
		out.Failed = true
		out.FailureReason = evt.EventType
	}
	return out, nil
}

func parseDecimalMinorUnits(dec string) (uint64, error) {
	s := strings.TrimSpace(dec)
	if s == "" {
		return 0, fmt.Errorf("empty decimal")
	}
	parts := strings.SplitN(s, ".", 2)
	whole, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, err
	}
	frac := uint64(0)
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 1 {
			f += "0"
		} else if len(f) > 2 {
			f = f[:2]
		}
		frac, err = strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, err
		}
	}
	return whole*100 + frac, nil
}
