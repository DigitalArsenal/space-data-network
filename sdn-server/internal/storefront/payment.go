package storefront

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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// PaymentProcessor handles payment verification and processing
type PaymentProcessor struct {
	store          *Store
	peerID         string
	chainVerifiers map[string]ChainVerifier
}

// NewPaymentProcessor creates a new payment processor.
// Optional ChainVerifier instances can be provided for blockchain verification.
func NewPaymentProcessor(store *Store, peerID string, verifiers ...ChainVerifier) *PaymentProcessor {
	pp := &PaymentProcessor{
		store:          store,
		peerID:         peerID,
		chainVerifiers: make(map[string]ChainVerifier),
	}
	for _, v := range verifiers {
		pp.chainVerifiers[v.Chain()] = v
	}
	return pp
}

// stripeAPIBase is the Stripe API base URL. Tests override this to intercept HTTP calls.
var stripeAPIBase = "https://api.stripe.com"

const (
	stripeSigTolerance = 5 * time.Minute
)

// CryptoPaymentRequest represents a crypto payment verification request
type CryptoPaymentRequest struct {
	RequestID        string        `json:"request_id"`
	TxHash           string        `json:"tx_hash"`
	Chain            string        `json:"chain"` // ethereum, solana, bitcoin
	SenderAddress    string        `json:"sender_address"`
	RecipientAddress string        `json:"recipient_address"`
	Reference        string        `json:"reference"`
	Amount           uint64        `json:"amount"`
	AmountExact      string        `json:"amount_exact,omitempty"` // exact base-10 integer string for > uint64 (e.g. > 18.44 ETH wei)
	Currency         string        `json:"currency"`
	AssetContract    string        `json:"asset_contract"`
	NativeAsset      bool          `json:"native_asset"`
	Method           PaymentMethod `json:"method"`
}

// CryptoPaymentResult represents the result of crypto payment verification
type CryptoPaymentResult struct {
	Verified          bool   `json:"verified"`
	ConfirmationBlock uint64 `json:"confirmation_block"`
	CurrentBlock      uint64 `json:"current_block,omitempty"`
	Confirmations     uint64 `json:"confirmations,omitempty"`
	Chain             string `json:"chain,omitempty"`
	Asset             string `json:"asset,omitempty"`
	AssetContract     string `json:"asset_contract,omitempty"`
	NativeAsset       bool   `json:"native_asset,omitempty"`
	Amount            uint64 `json:"amount,omitempty"`
	AmountExact       string `json:"amount_exact,omitempty"` // exact base-10 integer string (math/big.Int)
	RecipientAddress  string `json:"recipient_address,omitempty"`
	SenderAddress     string `json:"sender_address,omitempty"`
	Error             string `json:"error,omitempty"`
}

// VerifyCryptoPayment verifies a crypto payment on chain
// In production, this would connect to blockchain RPC nodes.
// Currently implements verification stub with status tracking.
func (pp *PaymentProcessor) VerifyCryptoPayment(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error) {
	if req.TxHash == "" {
		return &CryptoPaymentResult{Verified: false, Error: "tx_hash required"}, nil
	}

	// Update purchase with payment info
	if err := pp.store.UpdatePurchasePayment(req.RequestID, req.TxHash, req.Chain, req.SenderAddress); err != nil {
		return nil, fmt.Errorf("failed to update purchase payment: %w", err)
	}

	// Mark payment as detected
	if err := pp.store.UpdatePurchaseStatus(req.RequestID, PurchaseStatusPaymentDetected, "Payment detected on "+req.Chain); err != nil {
		return nil, err
	}

	// Chain-specific verification via registered verifier
	verifier, ok := pp.chainVerifiers[req.Chain]
	if !ok {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("no verifier configured for chain: %s", req.Chain)}, nil
	}
	return verifier.VerifyTransaction(ctx, req)
}

// CreateCryptoBuyerIntent records the exact payment terms the buyer must use.
func (pp *PaymentProcessor) CreateCryptoBuyerIntent(ctx context.Context, req *CreateCryptoIntentRequest) (*CryptoBuyerIntent, error) {
	_ = ctx

	purchase, _, _, err := pp.resolveCheckoutContext(req.RequestID)
	if err != nil {
		return nil, err
	}

	chain := normalizePaymentToken(req.Chain)
	if chain == "" {
		chain = defaultChainForPaymentMethod(purchase.PaymentMethod)
	}
	if chain == "" {
		return nil, fmt.Errorf("chain is required for crypto payment intent")
	}

	asset := normalizePaymentToken(req.Asset)
	if asset == "" {
		asset = normalizePaymentToken(purchase.PaymentCurrency)
	}
	if asset == "" {
		asset = defaultAssetForPaymentMethod(purchase.PaymentMethod)
	}
	if asset == "" {
		return nil, fmt.Errorf("asset is required for crypto payment intent")
	}
	assetContract := normalizePaymentContract(req.AssetContract, chain)
	nativeAsset := req.NativeAsset || isNativePaymentAsset(chain, asset, assetContract)

	// The payout recipient is server-authoritative: it is derived ONLY from
	// operator/provider configuration, never from the request body. Before
	// this fix, an absent req.Recipient fell back to the operator env var,
	// but a PRESENT req.Recipient was trusted outright — letting a buyer
	// point the intent at an address they control. The confirm-time chain
	// check (validateVerifiedCryptoPayment) faithfully verifies payment
	// against whatever recipient the intent recorded, so a client-controlled
	// recipient meant a buyer could pay themselves and still pass
	// verification. Any client-supplied req.Recipient is now only used as an
	// expectation to fail closed against, never as a source of truth; and if
	// no server-side recipient is configured for this chain at all, intent
	// creation is rejected rather than accepting a client value.
	recipient := strings.TrimSpace(os.Getenv("SDN_CRYPTO_" + strings.ToUpper(chain) + "_RECIPIENT"))
	if recipient == "" {
		return nil, fmt.Errorf("no server-configured recipient for chain %q; set SDN_CRYPTO_%s_RECIPIENT before accepting crypto payments on this chain", chain, strings.ToUpper(chain))
	}
	if clientRecipient := strings.TrimSpace(req.Recipient); clientRecipient != "" && !samePaymentAddress(clientRecipient, recipient, chain) {
		return nil, fmt.Errorf("requested recipient does not match the server-configured recipient for chain %q", chain)
	}

	expiresAt := req.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = purchase.PaymentDeadline
	}
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(30 * time.Minute)
	}

	method := req.Method
	if method == 0 {
		method = purchase.PaymentMethod
	}
	reference := fmt.Sprintf("crypto:%s:%s", purchase.RequestID, generateToken(8))
	intent := &CryptoBuyerIntent{
		Reference:     reference,
		RequestID:     purchase.RequestID,
		Chain:         chain,
		Asset:         asset,
		AssetContract: assetContract,
		NativeAsset:   nativeAsset,
		Amount:        purchase.PaymentAmount,
		Recipient:     recipient,
		Method:        method,
		CreatedAt:     time.Now(),
		ExpiresAt:     expiresAt,
	}
	secret, err := pp.intentSigningSecret()
	if err != nil {
		return nil, fmt.Errorf("failed to establish crypto intent signing secret: %w", err)
	}
	signCryptoBuyerIntent(intent, secret)
	if err := pp.store.CreateCryptoBuyerIntent(intent); err != nil {
		return nil, err
	}
	if err := pp.store.UpdatePurchaseFiatIntent(purchase.RequestID, reference); err != nil {
		log.Warnf("Failed to store crypto payment reference for %s: %v", purchase.RequestID, err)
	}
	return intent, nil
}

// SubmitCryptoPayment validates a buyer-submitted transaction against the
// server-created intent before consulting a chain verifier.
func (pp *PaymentProcessor) SubmitCryptoPayment(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error) {
	if strings.TrimSpace(req.Reference) == "" {
		return &CryptoPaymentResult{Verified: false, Error: "payment reference required"}, nil
	}
	if strings.TrimSpace(req.TxHash) == "" {
		return &CryptoPaymentResult{Verified: false, Error: "tx_hash required"}, nil
	}

	intent, err := pp.store.GetCryptoBuyerIntent(req.Reference)
	if err != nil {
		return nil, err
	}
	if intent == nil {
		return &CryptoPaymentResult{Verified: false, Error: "payment reference not found"}, nil
	}
	secret, err := pp.intentSigningSecret()
	if err != nil {
		return nil, fmt.Errorf("failed to establish crypto intent signing secret: %w", err)
	}
	if !verifyCryptoBuyerIntentSignature(intent, secret) {
		return &CryptoPaymentResult{Verified: false, Error: "payment intent signature invalid"}, nil
	}
	if intent.RequestID != req.RequestID {
		return &CryptoPaymentResult{Verified: false, Error: "payment reference reused for a different purchase"}, nil
	}
	if !intent.UsedAt.IsZero() && intent.UsedAt.Unix() != 0 {
		return &CryptoPaymentResult{Verified: false, Error: "payment reference reused"}, nil
	}
	if !intent.ExpiresAt.IsZero() && time.Now().After(intent.ExpiresAt) {
		return &CryptoPaymentResult{Verified: false, Error: "payment reference expired"}, nil
	}
	if normalizePaymentToken(req.Chain) != intent.Chain {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("wrong chain: got %s want %s", req.Chain, intent.Chain)}, nil
	}
	if normalizePaymentToken(req.Currency) != intent.Asset {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("wrong asset: got %s want %s", req.Currency, intent.Asset)}, nil
	}
	if normalizePaymentContract(req.AssetContract, intent.Chain) != intent.AssetContract {
		return &CryptoPaymentResult{Verified: false, Error: "wrong token contract"}, nil
	}
	if req.Amount != intent.Amount {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("wrong amount: got %d want %d", req.Amount, intent.Amount)}, nil
	}
	if !samePaymentAddress(req.RecipientAddress, intent.Recipient, intent.Chain) {
		return &CryptoPaymentResult{Verified: false, Error: "wrong recipient"}, nil
	}

	verifier, ok := pp.chainVerifiers[intent.Chain]
	if !ok {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("no verifier configured for chain: %s", intent.Chain)}, nil
	}
	result, err := verifier.VerifyTransaction(ctx, req)
	if err != nil || result == nil || !result.Verified {
		return result, err
	}
	if policyErr := validateVerifiedCryptoPayment(intent, req, result); policyErr != "" {
		return &CryptoPaymentResult{Verified: false, ConfirmationBlock: result.ConfirmationBlock, CurrentBlock: result.CurrentBlock, Confirmations: result.Confirmations, Error: policyErr}, nil
	}

	// Anti-replay: the same on-chain transaction may only ever satisfy one
	// payment intent. Without this, a single confirmed payment could be
	// resubmitted against unrelated purchase requests (their own intents
	// would independently pass recipient/amount/asset checks if the attacker
	// controls or reuses the same recipient+amount) and mint a grant for
	// each one at no additional on-chain cost.
	//
	// The hash is normalized before being used as the replay key: Ethereum
	// and Bitcoin transaction hashes are hex and case-insensitive on-chain
	// (a node will resolve "0xABC..." and "0xabc..." to the identical
	// transaction), so submitting the same hash in a different case must
	// not bypass the ledger. Solana signatures are base58, where case IS
	// significant, so they are left untouched.
	if err := pp.store.ConsumeTxHash(intent.Chain, normalizeTxHashForReplayLedger(intent.Chain, req.TxHash), intent.Reference, intent.RequestID); err != nil {
		if errors.Is(err, ErrTxHashAlreadyConsumed) {
			return &CryptoPaymentResult{Verified: false, Error: "transaction hash already used for a different payment"}, nil
		}
		return nil, err
	}

	if err := pp.store.MarkCryptoBuyerIntentUsed(intent.Reference, intent.RequestID, req.TxHash); err != nil {
		return &CryptoPaymentResult{Verified: false, Error: err.Error()}, nil
	}
	if err := pp.store.UpdatePurchasePayment(req.RequestID, req.TxHash, intent.Chain, req.SenderAddress); err != nil {
		return nil, err
	}
	if err := pp.store.UpdatePurchaseConfirmationBlock(req.RequestID, result.ConfirmationBlock); err != nil {
		return nil, err
	}
	if err := pp.store.UpdatePurchaseStatus(req.RequestID, PurchaseStatusPaymentDetected, "Crypto payment detected on "+intent.Chain); err != nil {
		return nil, err
	}

	return result, nil
}

// intentSigningSecret returns the HMAC key used to sign/verify crypto buyer
// intents. It NEVER falls back to public data (the peer ID was previously
// used as a fallback, but a peer ID is publicly known, which would let
// anyone forge a validly "signed" intent). When
// SDN_CRYPTO_INTENT_SIGNING_SECRET is unset, a cryptographically random
// 32-byte secret is generated once and persisted in the storefront Store (see
// Store.GetOrCreateSecret) so it is stable across process restarts; without a
// store to persist it in, secret establishment fails closed rather than
// generating an ephemeral value that would invalidate every previously
// issued intent signature on the next restart.
func (pp *PaymentProcessor) intentSigningSecret() ([]byte, error) {
	if secret := strings.TrimSpace(os.Getenv("SDN_CRYPTO_INTENT_SIGNING_SECRET")); secret != "" {
		return []byte(secret), nil
	}
	if pp.store == nil {
		return nil, fmt.Errorf("SDN_CRYPTO_INTENT_SIGNING_SECRET is not set and no store is available to persist a generated secret")
	}
	persisted, err := pp.store.GetOrCreateSecret("crypto_intent_signing_secret", 32)
	if err != nil {
		return nil, fmt.Errorf("failed to establish a persisted crypto intent signing secret: %w", err)
	}
	if strings.TrimSpace(persisted) == "" {
		return nil, fmt.Errorf("persisted crypto intent signing secret is empty")
	}
	return []byte(persisted), nil
}

func signCryptoBuyerIntent(intent *CryptoBuyerIntent, secret []byte) {
	intent.IntentDigest = cryptoIntentDigest(intent)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(intent.IntentDigest))
	intent.IntentSig = hex.EncodeToString(mac.Sum(nil))
}

func verifyCryptoBuyerIntentSignature(intent *CryptoBuyerIntent, secret []byte) bool {
	if intent == nil || strings.TrimSpace(intent.IntentDigest) == "" || strings.TrimSpace(intent.IntentSig) == "" {
		return false
	}
	if !hmac.Equal([]byte(intent.IntentDigest), []byte(cryptoIntentDigest(intent))) {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(intent.IntentDigest))
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(intent.IntentSig)), []byte(want))
}

func cryptoIntentDigest(intent *CryptoBuyerIntent) string {
	payload := strings.Join([]string{
		intent.Reference,
		intent.RequestID,
		intent.Chain,
		intent.Asset,
		intent.AssetContract,
		strconv.FormatBool(intent.NativeAsset),
		strconv.FormatUint(intent.Amount, 10),
		intent.Recipient,
		strconv.Itoa(int(intent.Method)),
		strconv.FormatInt(intent.CreatedAt.Unix(), 10),
		strconv.FormatInt(intent.ExpiresAt.Unix(), 10),
	}, "\n")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// validateVerifiedCryptoPayment re-checks a chain verifier's result against
// the buyer's signed payment intent before the payment is allowed to settle.
//
// This is the fail-closed gate: every identity-binding field (chain,
// recipient, amount, and asset-or-contract) MUST be present in the
// verifier's result. A verifier that could not determine one of these
// fields — RPC returned a partial record, a chain client's parsing gave up,
// whatever the reason — must not let the payment through on the strength of
// the fields it happened to resolve. Missing == reject, never skip-the-check.
//
// Amount is matched exactly (not >=): the buyer's intent records one exact
// price, and the crypto payment intents in this codebase have never allowed
// "overpay and get change assumed as tip" semantics, so exact-match is kept
// as the existing contract rather than loosened to a >= comparison.
//
// SenderAddress is the one field that is intentionally NOT fail-closed here:
// CryptoBuyerIntent does not record an "expected sender" (only the provider's
// recipient address is pinned at intent-creation time), so there is no
// ground truth to fail closed against. It is verified only when the buyer's
// own submission claims a sender AND the verifier could resolve one --- in
// that case they must agree.
func validateVerifiedCryptoPayment(intent *CryptoBuyerIntent, req *CryptoPaymentRequest, result *CryptoPaymentResult) string {
	if result.CurrentBlock > 0 && result.ConfirmationBlock > 0 && result.CurrentBlock < result.ConfirmationBlock {
		return "stale block height"
	}
	if result.Confirmations > 0 && result.CurrentBlock > 0 && result.ConfirmationBlock > 0 {
		expected := result.CurrentBlock - result.ConfirmationBlock
		if result.CurrentBlock < result.ConfirmationBlock || result.Confirmations > expected+1 {
			return "stale block height"
		}
	}

	if strings.TrimSpace(result.Chain) == "" {
		return "chain verifier did not report a chain"
	}
	if normalizePaymentToken(result.Chain) != intent.Chain {
		return fmt.Sprintf("wrong chain: got %s want %s", result.Chain, intent.Chain)
	}

	if strings.TrimSpace(result.RecipientAddress) == "" {
		return "chain verifier did not report a recipient address"
	}
	if !samePaymentAddress(result.RecipientAddress, intent.Recipient, intent.Chain) {
		return "wrong recipient"
	}

	if result.AmountExact != "" && req.AmountExact != "" {
		gotBig, err1 := parseDecimalBigInt(result.AmountExact)
		wantBig, err2 := parseDecimalBigInt(req.AmountExact)
		if err1 != nil || err2 != nil || gotBig.Sign() <= 0 {
			return "chain verifier reported an invalid exact payment amount"
		}
		if gotBig.Cmp(wantBig) != 0 {
			return fmt.Sprintf("wrong exact amount: got %s want %s", gotBig.String(), wantBig.String())
		}
	} else {
		if result.Amount == 0 {
			return "chain verifier did not report a payment amount"
		}
		if result.Amount != intent.Amount {
			return fmt.Sprintf("wrong amount: got %d want %d", result.Amount, intent.Amount)
		}
	}

	if result.NativeAsset != intent.NativeAsset {
		return "wrong token contract/native asset"
	}
	if intent.NativeAsset {
		if strings.TrimSpace(result.Asset) == "" {
			return "chain verifier did not report an asset"
		}
		if normalizePaymentToken(result.Asset) != intent.Asset {
			return fmt.Sprintf("wrong asset: got %s want %s", result.Asset, intent.Asset)
		}
	} else {
		if strings.TrimSpace(result.AssetContract) == "" {
			return "chain verifier did not report a token contract"
		}
		if normalizePaymentContract(result.AssetContract, intent.Chain) != intent.AssetContract {
			return "wrong token contract"
		}
	}

	if result.SenderAddress != "" && strings.TrimSpace(req.SenderAddress) != "" &&
		!samePaymentAddress(result.SenderAddress, req.SenderAddress, intent.Chain) {
		return "wrong sender"
	}

	return ""
}

func normalizePaymentContract(value, chain string) string {
	contract := strings.TrimSpace(value)
	if contract == "" {
		return ""
	}
	if strings.EqualFold(chain, "ethereum") {
		return strings.ToLower(contract)
	}
	return contract
}

// normalizeTxHashForReplayLedger canonicalizes a transaction hash before it
// is used as the anti-replay key. Ethereum/Bitcoin hashes are hex and
// case-insensitive on-chain, so they are lowercased; Solana signatures are
// base58, where case is semantically significant, so they pass through
// unchanged.
func normalizeTxHashForReplayLedger(chain, txHash string) string {
	txHash = strings.TrimSpace(txHash)
	switch chain {
	case "ethereum", "bitcoin":
		return strings.ToLower(txHash)
	default:
		return txHash
	}
}

func isNativePaymentAsset(chain, asset, contract string) bool {
	if contract != "" {
		return false
	}
	switch chain {
	case "ethereum":
		return asset == "eth"
	case "solana":
		return asset == "sol" || asset == "solana"
	case "bitcoin":
		return asset == "btc" || asset == "bitcoin"
	default:
		return false
	}
}

// ProcessCredits processes a payment using SDN credits atomically.
func (pp *PaymentProcessor) ProcessCredits(ctx context.Context, requestID string, buyerPeerID string, amount uint64, providerPeerID string) error {
	if purchase, err := pp.store.GetPurchaseRequest(requestID); err != nil {
		return fmt.Errorf("failed to load purchase: %w", err)
	} else if purchase != nil {
		if purchase.CreditsTransactionID != "" &&
			(purchase.Status == PurchaseStatusPaymentConfirmed || purchase.Status == PurchaseStatusCompleted) {
			return nil
		}
		if purchase.BuyerPeerID != buyerPeerID {
			return fmt.Errorf("credits buyer mismatch for purchase %s", requestID)
		}
		if purchase.ProviderPeerID != "" && purchase.ProviderPeerID != providerPeerID {
			return fmt.Errorf("credits provider mismatch for purchase %s", requestID)
		}
		if purchase.PaymentAmount != amount {
			return fmt.Errorf("credits amount mismatch for purchase %s: got %d want %d", requestID, amount, purchase.PaymentAmount)
		}
		if purchase.PaymentMethod != PaymentMethodSDNCredits {
			return fmt.Errorf("purchase %s is not an SDN credits payment", requestID)
		}
	}

	txID := uuid.New().String()

	// Use atomic deduction to prevent double-spend race conditions.
	// AtomicDeductCredits checks balance >= amount and deducts in a single SQL statement.
	if err := pp.store.AtomicDeductCredits(buyerPeerID, amount); err != nil {
		return fmt.Errorf("failed to deduct credits: %w", err)
	}

	// Create transaction record
	tx := &CreditsTransaction{
		TransactionID: txID,
		FromPeerID:    buyerPeerID,
		ToPeerID:      providerPeerID,
		Amount:        amount,
		Type:          "purchase",
		Reference:     requestID,
		CreatedAt:     time.Now(),
		Status:        "completed",
	}

	if err := pp.store.CreateCreditsTransaction(tx); err != nil {
		// Refund on failure
		pp.store.UpdateCreditsBalance(buyerPeerID, int64(amount))
		return fmt.Errorf("failed to create credits transaction: %w", err)
	}

	// Credit to provider
	if err := pp.store.UpdateCreditsBalance(providerPeerID, int64(amount)); err != nil {
		// Refund buyer on failure
		pp.store.UpdateCreditsBalance(buyerPeerID, int64(amount))
		return fmt.Errorf("failed to credit provider: %w", err)
	}

	// Update purchase with credits tx ID
	pp.store.UpdatePurchaseCreditsTransaction(requestID, txID)
	pp.store.UpdatePurchaseStatus(requestID, PurchaseStatusPaymentConfirmed, "Credits payment confirmed")

	return nil
}

// FiatGatewayRequest represents a fiat payment request
type FiatGatewayRequest struct {
	RequestID     string            `json:"request_id"`
	Amount        uint64            `json:"amount"`   // In cents
	Currency      string            `json:"currency"` // USD, EUR
	BuyerPeerID   string            `json:"buyer_peer_id"`
	BuyerEmail    string            `json:"buyer_email"`
	Description   string            `json:"description"`
	SuccessURL    string            `json:"success_url"`
	CancelURL     string            `json:"cancel_url"`
	StripePriceID string            `json:"stripe_price_id,omitempty"`
	Mode          string            `json:"mode,omitempty"` // "payment" or "subscription"
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// FiatGatewayResult represents the result of creating a fiat payment intent
type FiatGatewayResult struct {
	PaymentIntentID string `json:"payment_intent_id"`
	ClientSecret    string `json:"client_secret"`
	CheckoutURL     string `json:"checkout_url"`
}

// StripeWebhookAction describes what a validated webhook means for purchase flow.
type StripeWebhookAction struct {
	EventType       string `json:"event_type"`
	EventID         string `json:"event_id,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	SubscriptionID  string `json:"subscription_id,omitempty"`
	CustomerID      string `json:"customer_id,omitempty"`
	AmountTotal     uint64 `json:"amount_total,omitempty"`
	Currency        string `json:"currency,omitempty"`
	Paid            bool   `json:"paid"`
	Failed          bool   `json:"failed,omitempty"`
	Revoke          bool   `json:"revoke,omitempty"`
	RevokeReason    string `json:"revoke_reason,omitempty"`
	FailureReason   string `json:"failure_reason,omitempty"`
	Processed       bool   `json:"processed,omitempty"`
}

type stripeEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

type stripeCheckoutSession struct {
	ID                string            `json:"id"`
	ClientReferenceID string            `json:"client_reference_id"`
	Metadata          map[string]string `json:"metadata"`
	Mode              string            `json:"mode"`
	PaymentStatus     string            `json:"payment_status"`
	Status            string            `json:"status"`
	AmountTotal       uint64            `json:"amount_total"`
	Currency          string            `json:"currency"`
	PaymentIntent     interface{}       `json:"payment_intent"`
	Subscription      interface{}       `json:"subscription"`
	Customer          interface{}       `json:"customer"`
}

type stripeLifecycleObject struct {
	ID            string            `json:"id"`
	Metadata      map[string]string `json:"metadata"`
	PaymentIntent interface{}       `json:"payment_intent"`
	Subscription  interface{}       `json:"subscription"`
	Customer      interface{}       `json:"customer"`
	Charge        interface{}       `json:"charge"`
}

type stripeCheckoutResponse struct {
	ID           string `json:"id"`
	URL          string `json:"url"`
	ClientSecret string `json:"client_secret"`
	Error        *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// CreateFiatPaymentIntent creates a server-priced Stripe Checkout session for
// an existing purchase request. Amount, currency, and pricing terms are derived
// strictly server-side from the canonical purchase and listing tier; client
// overrides (amount, currency, stripe_price_id) are rejected.
func (pp *PaymentProcessor) CreateFiatPaymentIntent(ctx context.Context, req *FiatGatewayRequest) (*FiatGatewayResult, error) {
	if req == nil {
		return nil, fmt.Errorf("fiat gateway request is required")
	}
	if strings.TrimSpace(req.StripePriceID) != "" {
		return nil, fmt.Errorf("client-supplied stripe_price_id is not permitted")
	}

	purchase, listing, tier, err := pp.resolveCheckoutContext(req.RequestID)
	if err != nil {
		return nil, err
	}

	amount := tier.PriceAmount
	if amount == 0 && purchase != nil {
		amount = purchase.PaymentAmount
	}
	if purchase != nil && purchase.PaymentAmount > 0 && purchase.PaymentAmount != amount {
		amount = purchase.PaymentAmount
	}
	if amount == 0 {
		return nil, fmt.Errorf("amount must be greater than zero")
	}
	if req.Amount > 0 && req.Amount != amount {
		return nil, fmt.Errorf("requested amount %d does not match canonical price %d", req.Amount, amount)
	}

	currency := strings.ToLower(strings.TrimSpace(tier.PriceCurrency))
	if currency == "" && purchase != nil {
		currency = strings.ToLower(strings.TrimSpace(purchase.PaymentCurrency))
	}
	if currency == "" {
		currency = "usd"
	}
	if reqCurrency := strings.ToLower(strings.TrimSpace(req.Currency)); reqCurrency != "" && reqCurrency != currency {
		return nil, fmt.Errorf("requested currency %q does not match canonical currency %q", reqCurrency, currency)
	}

	secret := strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY"))
	if secret == "" {
		if !devPaymentsEnabled() {
			return nil, fmt.Errorf("STRIPE_SECRET_KEY is not configured")
		}
		intentID := "pi_stub_" + uuid.New().String()[:8]
		log.Infof("Created fiat payment intent (dev stub): %s (amount: %d %s)", intentID, amount, strings.ToUpper(currency))
		_ = pp.store.UpdatePurchaseFiatIntent(req.RequestID, intentID)
		return &FiatGatewayResult{
			PaymentIntentID: intentID,
			ClientSecret:    "secret_" + intentID,
			CheckoutURL:     fmt.Sprintf("https://checkout.stripe.com/pay/%s", intentID),
		}, nil
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "payment" && mode != "subscription" {
		if listing != nil && listing.AccessType == AccessTypeSubscription {
			mode = "subscription"
		} else {
			mode = "payment"
		}
	}

	successURL := strings.TrimSpace(req.SuccessURL)
	if successURL == "" {
		successURL = strings.TrimSpace(os.Getenv("STRIPE_SUCCESS_URL"))
	}
	cancelURL := strings.TrimSpace(req.CancelURL)
	if cancelURL == "" {
		cancelURL = strings.TrimSpace(os.Getenv("STRIPE_CANCEL_URL"))
	}
	if successURL == "" || cancelURL == "" {
		return nil, fmt.Errorf("success_url and cancel_url are required (request or STRIPE_SUCCESS_URL/STRIPE_CANCEL_URL)")
	}

	buyerEmail := strings.TrimSpace(req.BuyerEmail)
	if buyerEmail == "" && purchase != nil {
		buyerEmail = strings.TrimSpace(purchase.BuyerEmail)
	}

	description := strings.TrimSpace(req.Description)
	if description == "" {
		description = "Space Data Network purchase"
		if listing != nil {
			description = listing.Title
		}
		if purchase != nil && purchase.TierName != "" {
			description += " - " + purchase.TierName
		}
	}

	values := url.Values{}
	values.Set("mode", mode)
	values.Set("success_url", successURL)
	values.Set("cancel_url", cancelURL)
	values.Set("client_reference_id", req.RequestID)
	values.Set("metadata[request_id]", req.RequestID)
	if purchase != nil {
		values.Set("metadata[listing_id]", purchase.ListingID)
		values.Set("metadata[tier_name]", purchase.TierName)
		values.Set("metadata[buyer_peer_id]", purchase.BuyerPeerID)
	}
	for k, v := range req.Metadata {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		values.Set("metadata["+key+"]", v)
	}
	if buyerEmail != "" {
		values.Set("customer_email", buyerEmail)
	}

	values.Set("line_items[0][price_data][currency]", currency)
	values.Set("line_items[0][price_data][unit_amount]", strconv.FormatUint(amount, 10))
	values.Set("line_items[0][price_data][product_data][name]", description)
	if mode == "subscription" {
		interval, intervalCount := recurringInterval(tier)
		values.Set("line_items[0][price_data][recurring][interval]", interval)
		if intervalCount > 1 {
			values.Set("line_items[0][price_data][recurring][interval_count]", strconv.Itoa(intervalCount))
		}
	}
	values.Set("line_items[0][quantity]", "1")

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, stripeAPIBase+"/v1/checkout/sessions", strings.NewReader(values.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build stripe checkout request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+secret)
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("stripe checkout request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read stripe response: %w", err)
	}

	var stripeResp stripeCheckoutResponse
	_ = json.Unmarshal(body, &stripeResp)

	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(body))
		if stripeResp.Error != nil && stripeResp.Error.Message != "" {
			msg = stripeResp.Error.Message
		}
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, fmt.Errorf("stripe checkout failed: status=%d message=%s", resp.StatusCode, msg)
	}
	if stripeResp.ID == "" {
		return nil, fmt.Errorf("stripe checkout response missing session id")
	}

	_ = pp.store.UpdatePurchaseFiatIntent(req.RequestID, stripeResp.ID)
	_ = pp.store.UpdatePurchaseStatus(req.RequestID, PurchaseStatusPending, "Stripe checkout session created")

	log.Infof("Created Stripe checkout session: %s mode=%s amount=%d %s", stripeResp.ID, mode, amount, strings.ToUpper(currency))

	return &FiatGatewayResult{
		PaymentIntentID: stripeResp.ID,
		ClientSecret:    stripeResp.ClientSecret,
		CheckoutURL:     stripeResp.URL,
	}, nil
}

// RefundCredits processes a credits refund
func (pp *PaymentProcessor) RefundCredits(ctx context.Context, requestID string, buyerPeerID string, amount uint64, providerPeerID string) error {
	txID := uuid.New().String()
	tx := &CreditsTransaction{
		TransactionID: txID,
		FromPeerID:    providerPeerID,
		ToPeerID:      buyerPeerID,
		Amount:        amount,
		Type:          "refund",
		Reference:     requestID,
		CreatedAt:     time.Now(),
		Status:        "completed",
	}

	if err := pp.store.CreateCreditsTransaction(tx); err != nil {
		return fmt.Errorf("failed to create refund transaction: %w", err)
	}

	// Deduct from provider
	if err := pp.store.UpdateCreditsBalance(providerPeerID, -int64(amount)); err != nil {
		return fmt.Errorf("failed to deduct from provider: %w", err)
	}

	// Credit to buyer
	if err := pp.store.UpdateCreditsBalance(buyerPeerID, int64(amount)); err != nil {
		pp.store.UpdateCreditsBalance(providerPeerID, int64(amount))
		return fmt.Errorf("failed to credit buyer: %w", err)
	}

	return nil
}

// HandleStripeWebhook validates and interprets a Stripe webhook payload.
func (pp *PaymentProcessor) HandleStripeWebhook(ctx context.Context, signatureHeader string, payload []byte) (*StripeWebhookAction, error) {
	_ = ctx

	webhookSecret := strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET"))
	if webhookSecret == "" {
		return nil, fmt.Errorf("STRIPE_WEBHOOK_SECRET is not configured")
	}
	if err := verifyStripeSignature(payload, signatureHeader, webhookSecret, stripeSigTolerance); err != nil {
		return nil, err
	}

	var evt stripeEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil, fmt.Errorf("invalid stripe event payload: %w", err)
	}
	if strings.TrimSpace(evt.ID) == "" {
		return nil, fmt.Errorf("stripe event missing id")
	}

	action := &StripeWebhookAction{EventID: strings.TrimSpace(evt.ID), EventType: evt.Type}

	switch evt.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded",
		"checkout.session.async_payment_failed", "checkout.session.expired":
		var session stripeCheckoutSession
		if err := json.Unmarshal(evt.Data.Object, &session); err != nil {
			return nil, fmt.Errorf("invalid checkout session payload: %w", err)
		}

		action.SessionID = session.ID
		action.PaymentIntentID = asString(session.PaymentIntent)
		action.SubscriptionID = asString(session.Subscription)
		action.CustomerID = asString(session.Customer)
		action.AmountTotal = session.AmountTotal
		action.Currency = strings.ToUpper(strings.TrimSpace(session.Currency))
		action.RequestID = strings.TrimSpace(session.ClientReferenceID)
		if action.RequestID == "" && session.Metadata != nil {
			action.RequestID = strings.TrimSpace(session.Metadata["request_id"])
		}
		if evt.Type == "checkout.session.async_payment_failed" || evt.Type == "checkout.session.expired" {
			action.Failed = true
			action.FailureReason = evt.Type
		} else {
			// Never treat session.Status == "complete" alone as paid: async payment
			// methods (ACH/SEPA/Boleto) emit completed with payment_status="unpaid".
			action.Paid = strings.EqualFold(session.PaymentStatus, "paid") || strings.EqualFold(session.PaymentStatus, "no_payment_required")
		}

	case "charge.refunded", "charge.dispute.created",
		"customer.subscription.deleted", "customer.subscription.paused",
		"invoice.payment_failed":
		var obj stripeLifecycleObject
		if err := json.Unmarshal(evt.Data.Object, &obj); err != nil {
			return nil, fmt.Errorf("invalid stripe lifecycle payload: %w", err)
		}
		action.PaymentIntentID = asString(obj.PaymentIntent)
		action.SubscriptionID = asString(obj.Subscription)
		if strings.HasPrefix(evt.Type, "customer.subscription.") && action.SubscriptionID == "" {
			action.SubscriptionID = strings.TrimSpace(obj.ID)
		}
		action.CustomerID = asString(obj.Customer)
		if obj.Metadata != nil {
			action.RequestID = strings.TrimSpace(obj.Metadata["request_id"])
		}
		action.Revoke = true
		action.RevokeReason = evt.Type

	default:
		// No purchase action required for other events.
	}

	return action, nil
}

func (pp *PaymentProcessor) resolveCheckoutContext(requestID string) (*PurchaseRequest, *Listing, *PricingTier, error) {
	if strings.TrimSpace(requestID) == "" {
		return nil, nil, nil, fmt.Errorf("request_id is required")
	}

	purchase, err := pp.store.GetPurchaseRequest(requestID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to load purchase request: %w", err)
	}
	if purchase == nil {
		return nil, nil, nil, fmt.Errorf("purchase request not found: %s", requestID)
	}

	listing, err := pp.store.GetListing(purchase.ListingID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to load listing: %w", err)
	}
	if listing == nil {
		return nil, nil, nil, fmt.Errorf("listing not found: %s", purchase.ListingID)
	}

	var tier *PricingTier
	for i := range listing.Pricing {
		if listing.Pricing[i].Name == purchase.TierName {
			tier = &listing.Pricing[i]
			break
		}
	}
	if tier == nil {
		return nil, nil, nil, fmt.Errorf("tier not found: %s", purchase.TierName)
	}

	return purchase, listing, tier, nil
}

func recurringInterval(tier *PricingTier) (string, int) {
	if tier == nil || tier.DurationDays == 0 {
		return "month", 1
	}

	days := int(tier.DurationDays)
	switch {
	case days >= 365 && days%365 == 0:
		return "year", max(1, days/365)
	case days >= 30 && days%30 == 0:
		return "month", max(1, days/30)
	case days >= 7 && days%7 == 0:
		return "week", max(1, days/7)
	default:
		return "day", max(1, days)
	}
}

func verifyStripeSignature(payload []byte, signatureHeader, secret string, tolerance time.Duration) error {
	timestamp, signatures := parseStripeSignatureHeader(signatureHeader)
	if timestamp == "" || len(signatures) == 0 {
		return fmt.Errorf("missing stripe signature")
	}

	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid stripe timestamp: %w", err)
	}
	eventTime := time.Unix(ts, 0)
	now := time.Now()
	if now.Sub(eventTime) > tolerance || eventTime.Sub(now) > tolerance {
		return fmt.Errorf("stripe signature timestamp outside tolerance")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)

	for _, sigHex := range signatures {
		actual, err := hex.DecodeString(sigHex)
		if err != nil {
			continue
		}
		if hmac.Equal(actual, expected) {
			return nil
		}
	}

	return fmt.Errorf("stripe signature verification failed")
}

func parseStripeSignatureHeader(header string) (string, []string) {
	var timestamp string
	signatures := make([]string, 0, 1)

	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch strings.TrimSpace(kv[0]) {
		case "t":
			timestamp = strings.TrimSpace(kv[1])
		case "v1":
			signatures = append(signatures, strings.TrimSpace(kv[1]))
		}
	}

	return timestamp, signatures
}

func asString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", t))
	}
}

func normalizePaymentToken(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func defaultChainForPaymentMethod(method PaymentMethod) string {
	switch method {
	case PaymentMethodCryptoETH:
		return "ethereum"
	case PaymentMethodCryptoSOL:
		return "solana"
	case PaymentMethodCryptoBTC:
		return "bitcoin"
	default:
		return ""
	}
}

func defaultAssetForPaymentMethod(method PaymentMethod) string {
	switch method {
	case PaymentMethodCryptoETH:
		return "eth"
	case PaymentMethodCryptoSOL:
		return "sol"
	case PaymentMethodCryptoBTC:
		return "btc"
	default:
		return ""
	}
}

func samePaymentAddress(got, want, chain string) bool {
	got = strings.TrimSpace(got)
	want = strings.TrimSpace(want)
	if got == "" || want == "" {
		return false
	}
	switch chain {
	case "ethereum":
		return strings.EqualFold(got, want)
	default:
		return got == want
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
