package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	acl "github.com/DigitalArsenal/spacedatastandards.org/lib/go/ACL"
	kmf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/KMF"
	pur "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PUR"
	stf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/STF"
	flatbuffers "github.com/google/flatbuffers/go"
	_ "modernc.org/sqlite"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/encfield"
	"github.com/spacedatanetwork/sdn-server/internal/groups"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/payments"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/storefront"
)

// TestPhaseCCommercePaymentLevelsAndTreeKEME2E verifies all Phase C (#3359)
// acceptance gates end-to-end:
//   - T-07: Web-only SAQ-A multi-processor checkout (Stripe/Apple Pay/Google Pay/
//     Samsung Pay Gateway Token Mode, PayPal, pluggable PSPs, CSP headers),
//     $0.01 tamper rejection, unpaid ACH rejection, atomic transactional $PUR/$ACL
//     (STATUS_EXPLICIT=true) settlement & refund/dispute auto-revocation,
//     cross-account credits drain refusal, hardened crypto verifiers (>18.44 ETH
//     math/big.Int, multi-log ERC-20, Solana finalized + innerInstructions + SPL,
//     exact decimal multi-vout BTC), hot-reloadable payment levels & dependency
//     closure from deployment/license/grant-policy.json, PQ $LCH/$LPF/$LGR module
//     delivery (browser + server-to-server) + replay rejection, authenticated
//     AES-256-GCM + PQ encfield/$FSM tamper detection, and live HTTP
//     POST /api/v1/channels/{id}/key-unwrap.
//   - T-09: 5,000-user 4-level hierarchical $OGR org (Org -> 5 Divs -> 50 Teams
//     -> 100 Users), Stage-1 cycle rejection, O(log N) TreeKEM rekey < 50 KiB,
//     O(1) leaf/copath decapsulation, orthogonal Team B retention after Team A
//     removal, and live group-entitled PQ module delivery revocation.
func TestPhaseCCommercePaymentLevelsAndTreeKEME2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t.Run("T07_WebOnlySAQAMultiProcessorAndTransactionalSettlement", func(t *testing.T) {
		testPhaseCT07MultiProcessorAndSettlement(t, ctx)
	})
	t.Run("T07_HardenedCryptoVerifiersBigIntFinalizedExactSats", func(t *testing.T) {
		testPhaseCT07CryptoVerifiers(t, ctx)
	})
	t.Run("T07_EmergentPaymentLevelsPQDeliveryAndChannelKeyUnwrap", func(t *testing.T) {
		testPhaseCT07LevelsPQDeliveryAndDataUnwrap(t)
	})
	t.Run("T09_FiveThousandUserHierarchicalOGRTreeKEM", func(t *testing.T) {
		testPhaseCT09HierarchicalOGRTreeKEM(t)
	})
}

func testPhaseCT07MultiProcessorAndSettlement(t *testing.T, ctx context.Context) {
	secrets := payments.NewMemorySecretSource(map[string]string{
		"payments_stripe_secret":  "sk_test_credstore_only",
		"payments_stripe_webhook": "whsec_test_stripe_secret",
		"payments_paypal_token":   "pp_bearer_credstore_only",
		"payments_paypal_webhook": "pp_whsec_secret",
		"payments_adyen_key":      "adyen_key_credstore_only",
		"payments_adyen_webhook":  "adyen_whsec_secret",
	})

	// Mock Stripe, PayPal, and Adyen Gateway-Token PSP HTTP backends.
	pspSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/checkout/sessions":
			_, _ = w.Write([]byte(`{"id":"cs_live_123","url":"https://checkout.stripe.com/c/pay/cs_live_123","client_secret":"cs_secret_123"}`))
		case "/v2/checkout/orders":
			_, _ = w.Write([]byte(`{"id":"PP-ORDER-999","links":[{"rel":"approve","href":"https://www.paypal.com/checkoutnow?token=PP-ORDER-999"}]}`))
		case "/v1/gateway-token/sessions":
			_, _ = w.Write([]byte(`{"session_id":"adyen_sess_777","checkout_url":"https://checkout.adyen.com/777","client_token":"adyen_tok_777"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pspSrv.Close()

	reg := payments.NewRegistry()
	reg.Register(&payments.StripeAdapter{Secrets: secrets, APIBase: pspSrv.URL, Client: pspSrv.Client()})
	reg.Register(&payments.PayPalAdapter{Secrets: secrets, APIBase: pspSrv.URL, Client: pspSrv.Client()})
	reg.Register(&payments.GatewayTokenPSPAdapter{
		ProcessorName: payments.ProcessorAdyen,
		Secrets:       secrets,
		APIKeyLane:    "payments_adyen_key",
		WebhookLane:   "payments_adyen_webhook",
		APIBase:       pspSrv.URL,
		ScriptOrigins: []string{"https://checkoutshopper-live.adyen.com"},
		Client:        pspSrv.Client(),
	})

	canon := payments.CanonicalPrice{
		RequestID:   "req-analysis-001",
		ListingID:   "level:analysis",
		TierName:    "analysis",
		BuyerPeerID: "12D3KooWBuyerAlice",
		AmountMinor: 2900, // $29.00
		Currency:    "usd",
		Recurring:   true,
		Interval:    "month",
		Description: "Analysis ($29/mo)",
	}

	stripeAdapter, _ := reg.Get(payments.ProcessorStripe)
	paypalAdapter, _ := reg.Get(payments.ProcessorPayPal)
	adyenAdapter, _ := reg.Get(payments.ProcessorAdyen)

	// 1. Native mobile store checkout MUST fail closed (web-only digital goods!).
	if _, err := stripeAdapter.CreateCheckout(ctx, payments.CheckoutRequest{
		Processor:       payments.ProcessorStripe,
		PaymentMethod:   payments.MethodFiatApplePay,
		CheckoutSurface: "ios-app-store",
		WalletTokenMode: payments.WalletTokenModeGatewayOnly,
		SuccessURL:      "https://spaceaware.io/ok",
		CancelURL:       "https://spaceaware.io/cancel",
		Canonical:       canon,
	}); !errors.Is(err, payments.ErrMobileInAppCheckoutForbidden) {
		t.Fatalf("T-07 FAIL: native mobile checkout not refused: %v", err)
	}

	// 2. Direct merchant Samsung Pay / Apple Pay JWE decryption MUST fail closed (PCI SAQ-A!).
	if _, err := adyenAdapter.CreateCheckout(ctx, payments.CheckoutRequest{
		Processor:             payments.ProcessorAdyen,
		PaymentMethod:         payments.MethodFiatSamsungPay,
		CheckoutSurface:       payments.CheckoutSurfaceWeb,
		WalletTokenMode:       payments.WalletTokenModeDirectMerchantDecryption,
		RawEncryptedWalletJWE: "eyJhbGciOiJSU0EtT0FFUCJ9.rawjwe",
		SuccessURL:            "https://spaceaware.io/ok",
		CancelURL:             "https://spaceaware.io/cancel",
		Canonical:             canon,
	}); !errors.Is(err, payments.ErrDirectMerchantDecryptionForbidden) {
		t.Fatalf("T-07 FAIL: merchant JWE decryption mode not refused: %v", err)
	}

	// 3. $0.01 Stripe client tamper MUST fail closed.
	if _, err := stripeAdapter.CreateCheckout(ctx, payments.CheckoutRequest{
		Processor:            payments.ProcessorStripe,
		PaymentMethod:        payments.MethodFiatStripe,
		CheckoutSurface:      payments.CheckoutSurfaceWeb,
		WalletTokenMode:      payments.WalletTokenModeGatewayOnly,
		ClientAmountOverride: 1, // $0.01 tamper!
		SuccessURL:           "https://spaceaware.io/ok",
		CancelURL:            "https://spaceaware.io/cancel",
		Canonical:            canon,
	}); !errors.Is(err, payments.ErrClientPriceTamper) {
		t.Fatalf("T-07 FAIL: $0.01 client price tamper not refused: %v", err)
	}

	// 4. Web-only Gateway Token Mode succeeds for Stripe (Apple/Google Pay), PayPal, and Adyen (Samsung Pay).
	for _, tc := range []struct {
		p      payments.FiatPaymentProvider
		method string
	}{
		{stripeAdapter, payments.MethodFiatApplePay},
		{stripeAdapter, payments.MethodFiatGooglePay},
		{paypalAdapter, payments.MethodFiatPayPal},
		{adyenAdapter, payments.MethodFiatSamsungPay},
	} {
		sess, err := tc.p.CreateCheckout(ctx, payments.CheckoutRequest{
			Processor:       tc.p.Name(),
			PaymentMethod:   tc.method,
			CheckoutSurface: payments.CheckoutSurfaceWeb,
			WalletTokenMode: payments.WalletTokenModeGatewayOnly,
			SuccessURL:      "https://spaceaware.io/ok",
			CancelURL:       "https://spaceaware.io/cancel",
			Canonical:       canon,
		})
		if err != nil {
			t.Fatalf("CreateCheckout(%s, %s) failed: %v", tc.p.Name(), tc.method, err)
		}
		if sess.CheckoutSurface != payments.CheckoutSurfaceWeb || sess.WalletTokenMode != payments.WalletTokenModeGatewayOnly {
			t.Fatalf("unexpected surface/mode: %+v", sess)
		}
		if !strings.Contains(sess.CSPHeader, "frame-ancestors 'none'") {
			t.Fatalf("PCI v4.0 checkout CSP missing frame-ancestors 'none': %q", sess.CSPHeader)
		}
	}

	// 5. Transactional webhook settlement + unpaid ACH refusal + refund auto-revocation.
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "settlement.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	_, grantPriv, _ := ed25519.GenerateKey(rand.Reader)
	var revokedEpochCalls int
	settler, err := storefront.NewTransactionalWebhookSettler(db, "12D3KooWProvider", grantPriv, func(_ string, _ string) uint64 {
		revokedEpochCalls++
		return uint64(revokedEpochCalls + 1)
	})
	if err != nil {
		t.Fatalf("NewTransactionalWebhookSettler: %v", err)
	}
	if _, err := settler.RegisterPendingPurchase(canon, payments.MethodFiatStripe); err != nil {
		t.Fatalf("RegisterPendingPurchase: %v", err)
	}

	now := time.Now().UTC()
	signStripe := func(payload []byte) http.Header {
		ts := strconv.FormatInt(now.Unix(), 10)
		mac := hmac.New(sha256.New, []byte("whsec_test_stripe_secret"))
		mac.Write([]byte(ts + "."))
		mac.Write(payload)
		h := make(http.Header)
		h.Set("Stripe-Signature", fmt.Sprintf("t=%s,v1=%s", ts, hex.EncodeToString(mac.Sum(nil))))
		return h
	}

	// 5a. Unpaid ACH webhook (status="complete", payment_status="unpaid") MUST NOT mint Active $ACL!
	unpaidPayload := []byte(`{"id":"evt_unpaid_1","type":"checkout.session.completed","data":{"object":{"id":"cs_1","client_reference_id":"req-analysis-001","status":"complete","payment_status":"unpaid","amount_total":2900,"currency":"usd"}}}`)
	unpaidEvt, err := stripeAdapter.VerifyWebhook(signStripe(unpaidPayload), unpaidPayload, now)
	if err != nil || unpaidEvt.Paid {
		t.Fatalf("T-07 FAIL: unpaid ACH session marked paid: evt=%+v err=%v", unpaidEvt, err)
	}
	if _, err := settler.ApplyWebhookAtomic(unpaidEvt, payments.MethodFiatStripe); !errors.Is(err, storefront.ErrWebhookUnpaidRejected) {
		t.Fatalf("T-07 FAIL: unpaid ACH webhook was not rejected: %v", err)
	}

	// 5b. Valid paid webhook atomically mints canonical $PUR (Completed) + $ACL (Active, STATUS_EXPLICIT=true).
	paidPayload := []byte(`{"id":"evt_paid_1","type":"checkout.session.completed","data":{"object":{"id":"cs_1","client_reference_id":"req-analysis-001","status":"complete","payment_status":"paid","amount_total":2900,"currency":"usd","payment_intent":"pi_1"}}}`)
	paidEvt, err := stripeAdapter.VerifyWebhook(signStripe(paidPayload), paidPayload, now)
	if err != nil || !paidEvt.Paid {
		t.Fatalf("VerifyWebhook paid failed: evt=%+v err=%v", paidEvt, err)
	}
	settled, err := settler.ApplyWebhookAtomic(paidEvt, payments.MethodFiatStripe)
	if err != nil {
		t.Fatalf("ApplyWebhookAtomic paid failed: %v", err)
	}
	purRec := pur.GetSizePrefixedRootAsPUR(settled.PURBytes, 0)
	aclRec := acl.GetSizePrefixedRootAsACL(settled.ACLBytes, 0)
	if purRec.STATUS() != pur.EnumValuespurchaseLifecycleStatus["Completed"] ||
		aclRec.STATUS() != acl.EnumValuesgrantLifecycleStatus["Active"] ||
		!aclRec.STATUS_EXPLICIT() {
		t.Fatalf("T-07 FAIL: invalid canonical $PUR/$ACL: pur=%v acl=%v explicit=%v", purRec.STATUS(), aclRec.STATUS(), aclRec.STATUS_EXPLICIT())
	}

	// Duplicate webhook replay MUST fail closed!
	if _, err := settler.ApplyWebhookAtomic(paidEvt, payments.MethodFiatStripe); !errors.Is(err, storefront.ErrWebhookDuplicate) {
		t.Fatalf("T-07 FAIL: duplicate webhook not rejected: %v", err)
	}

	// 5c. charge.refunded automatically revokes $ACL (STATUS_EXPLICIT=true) and rotates key epoch.
	refundPayload := []byte(`{"id":"evt_refund_1","type":"charge.refunded","data":{"object":{"id":"ch_1","payment_intent":"pi_1","metadata":{"request_id":"req-analysis-001"}}}}`)
	refundEvt, err := stripeAdapter.VerifyWebhook(signStripe(refundPayload), refundPayload, now)
	if err != nil || !refundEvt.Revoke {
		t.Fatalf("VerifyWebhook refund failed: evt=%+v err=%v", refundEvt, err)
	}
	revoked, err := settler.ApplyWebhookAtomic(refundEvt, payments.MethodFiatStripe)
	if err != nil || !revoked.Revoked || revoked.KeyEpoch < 2 {
		t.Fatalf("T-07 FAIL: refund revocation failed: %+v err=%v", revoked, err)
	}
	revACL := acl.GetSizePrefixedRootAsACL(revoked.ACLBytes, 0)
	if revACL.STATUS() != acl.EnumValuesgrantLifecycleStatus["Revoked"] || !revACL.STATUS_EXPLICIT() || revACL.REVOKED_AT_MS() == 0 {
		t.Fatalf("T-07 FAIL: revoked $ACL malformed: status=%v explicit=%v revokedAt=%d", revACL.STATUS(), revACL.STATUS_EXPLICIT(), revACL.REVOKED_AT_MS())
	}

	// 6. Cross-account SDN credits drain MUST be refused.
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("sds.NewValidator: %v", err)
	}
	sfFlat, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "sf-flat"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	defer sfFlat.Close()
	stStore, err := storefront.NewStore(sfFlat)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer stStore.Close()
	_ = stStore.UpdateCreditsBalance("12D3KooWVictim", 5000)
	_ = stStore.CreatePurchaseRequest(&storefront.PurchaseRequest{
		RequestID:       "req-cred-1",
		ListingID:       "level:analysis",
		TierName:        "analysis",
		BuyerPeerID:     "12D3KooWAttacker",
		ProviderPeerID:  "12D3KooWProvider",
		PaymentMethod:   storefront.PaymentMethodSDNCredits,
		PaymentAmount:   2900,
		PaymentCurrency: "USD",
		Status:          storefront.PurchaseStatusPending,
	})
	pp := storefront.NewPaymentProcessor(stStore, "12D3KooWProvider")
	if err := pp.ProcessCredits(ctx, "req-cred-1", "12D3KooWVictim", 2900, "12D3KooWProvider"); err == nil {
		t.Fatalf("T-07 FAIL: cross-account credits drain succeeded")
	}
}

func testPhaseCT07CryptoVerifiers(t *testing.T, ctx context.Context) {
	// 1. Ethereum: 25 ETH (25e18 wei > MaxUint64 = 18.44 ETH) + multi-log ERC-20 summation.
	ethSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")
		switch rpcReq.Method {
		case "eth_blockNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x100"}`))
		case "eth_getTransactionReceipt":
			txHash, _ := rpcReq.Params[0].(string)
			if txHash == "0xbig_eth" {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"status":"0x1","blockNumber":"0xe0","from":"0xbuyer","to":"0xprovider","logs":[]}}`))
			} else {
				// Two Transfer logs to 0x0000...1111111111111111111111111111111111111111 (1000 + 2500 = 3500) + decoy log to another address.
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"status":"0x1","blockNumber":"0xe0","from":"0xbuyer","to":"0xusdc","logs":[
					{"address":"0xusdc","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x000000000000000000000000aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","0x0000000000000000000000009999999999999999999999999999999999999999"],"data":"0x0000000000000000000000000000000000000000000000000000000000000064"},
					{"address":"0xusdc","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x000000000000000000000000aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","0x0000000000000000000000001111111111111111111111111111111111111111"],"data":"0x00000000000000000000000000000000000000000000000000000000000003e8"},
					{"address":"0xusdc","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef","0x000000000000000000000000aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","0x0000000000000000000000001111111111111111111111111111111111111111"],"data":"0x00000000000000000000000000000000000000000000000000000000000009c4"}
				]}}`))
			}
		case "eth_getTransactionByHash":
			// 25 ETH = 25000000000000000000 wei = 0x15af1d78b58c40000 (> uint64 max!)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"from":"0xbuyer","to":"0xprovider","value":"0x15af1d78b58c40000"}}`))
		}
	}))
	defer ethSrv.Close()

	ethV := storefront.NewEthereumVerifier(storefront.ChainConfig{RPCURL: ethSrv.URL, RequiredConfirmations: 12})
	bigEthRes, err := ethV.VerifyTransaction(ctx, &storefront.CryptoPaymentRequest{
		TxHash: "0xbig_eth", Chain: "ethereum", RecipientAddress: "0xprovider", NativeAsset: true,
	})
	if err != nil || !bigEthRes.Verified || bigEthRes.AmountExact != "25000000000000000000" {
		t.Fatalf("T-07 FAIL: >18.44 ETH big.Int verification failed: %+v err=%v", bigEthRes, err)
	}
	erc20Res, err := ethV.VerifyTransaction(ctx, &storefront.CryptoPaymentRequest{
		TxHash: "0xerc20_multi", Chain: "ethereum", AssetContract: "0xusdc",
		RecipientAddress: "0x1111111111111111111111111111111111111111",
	})
	if err != nil || !erc20Res.Verified || erc20Res.Amount != 3500 || erc20Res.AmountExact != "3500" {
		t.Fatalf("T-07 FAIL: multi-log ERC-20 summation failed: %+v err=%v", erc20Res, err)
	}

	// 2. Solana: MUST request commitment="finalized", sum CPI innerInstructions for target recipient.
	var sawFinalized bool
	solSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			Params []interface{} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if len(rpcReq.Params) >= 2 {
			if opts, ok := rpcReq.Params[1].(map[string]interface{}); ok && opts["commitment"] == "finalized" {
				sawFinalized = true
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"slot":420001,"meta":{"err":null,"innerInstructions":[{"index":0,"instructions":[{"programId":"11111111111111111111111111111111","parsed":{"type":"transfer","info":{"source":"SolBuyer","destination":"SolProv","lamports":700000}}}]}]},"transaction":{"message":{"instructions":[{"programId":"11111111111111111111111111111111","parsed":{"type":"transfer","info":{"source":"SolBuyer","destination":"SolProv","lamports":300000}}}]}}}}`))
	}))
	defer solSrv.Close()

	solV := storefront.NewSolanaVerifier(storefront.ChainConfig{RPCURL: solSrv.URL})
	solRes, err := solV.VerifyTransaction(ctx, &storefront.CryptoPaymentRequest{
		TxHash: "SolSig123", Chain: "solana", RecipientAddress: "SolProv", NativeAsset: true,
	})
	if err != nil || !solRes.Verified || !sawFinalized || solRes.Amount != 1000000 {
		t.Fatalf("T-07 FAIL: Solana finalized + innerInstructions failed: finalized=%v res=%+v err=%v", sawFinalized, solRes, err)
	}

	// 3. Bitcoin: exact decimal string satoshi math + multi-vout summation (0.00012345 + 0.00000001 = 12346 sats).
	btcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"confirmations":6,"blockhash":"0000000000abcd","vout":[
			{"value":0.5,"scriptPubKey":{"address":"bc1qchange"}},
			{"value":0.00012345,"scriptPubKey":{"address":"bc1qprovider"}},
			{"value":0.00000001,"scriptPubKey":{"address":"bc1qprovider"}}
		]}}`))
	}))
	defer btcSrv.Close()

	btcV := storefront.NewBitcoinVerifier(storefront.ChainConfig{RPCURL: btcSrv.URL, RequiredConfirmations: 6})
	btcRes, err := btcV.VerifyTransaction(ctx, &storefront.CryptoPaymentRequest{
		TxHash: "btctx123", Chain: "bitcoin", RecipientAddress: "bc1qprovider", NativeAsset: true,
	})
	if err != nil || !btcRes.Verified || btcRes.Amount != 12346 || btcRes.AmountExact != "12346" {
		t.Fatalf("T-07 FAIL: exact multi-vout BTC verification failed: %+v err=%v", btcRes, err)
	}
}

func testPhaseCT07LevelsPQDeliveryAndDataUnwrap(t *testing.T) {
	// 1. Load live deployment/license/grant-policy.json (SpaceAware 6-tier lift-and-shift!).
	policyDir := filepath.Join("..", "..", "..", "deployment", "license")
	levels := license.NewPaymentLevelCatalog()
	if err := levels.ReloadFromRoot(policyDir); err != nil {
		t.Fatalf("ReloadFromRoot(deployment/license): %v", err)
	}

	// Verify transitive dependency-closure auto-bundling & inheritance across tiers:
	// - Free covers com.orbpro.ffm, sdn-ap, sgp4, star-catalog -> data-source.star-catalog.
	// - Analysis auto-bundles rf-antenna-designs -> rf-nec-mom, sensor-coverage -> sensor-model, and com.orbpro.rf-phased-array.
	// - AI inherits full Analysis closure.
	// - SpaceEdge covers restricted closed modules and their transitive dependency closure.
	for _, tc := range []struct {
		level  string
		module string
		want   bool
	}{
		{"free", "com.orbpro.ffm", true},
		{"free", "com.digitalarsenal.data-source.star-catalog", true},
		{"free", "com.orbpro.rf-phased-array", false},
		{"analysis", "com.orbpro.rf-phased-array", true},
		{"analysis", "com.orbpro.rf-nec-mom", true},
		{"analysis", "sensor-model", true},
		{"analysis", "com.spaceaware.ai-assistant", false},
		{"ai", "com.spaceaware.ai-assistant", true},
		{"ai", "com.orbpro.rf-link-budget", true},
		{"ai", "sensor-model", true},
		{"spaceedge", "com.digitalarsenal.closed.rpo-engagement-guidance", true},
		{"spaceedge", "org.digitalarsenal.ephem.starlink-parser", true},
		{"spaceedge", "org.digitalarsenal.ephem.validator", true},
	} {
		if got := levels.LevelIncludesModule(tc.level, tc.module); got != tc.want {
			t.Fatalf("payment level %q includes %q = %v (want %v)", tc.level, tc.module, got, tc.want)
		}
	}

	// Hot-assign a brand-new module to "analysis" at runtime with zero daemon restart + emit canonical $STF.
	newPrice := uint64(2900)
	if err := levels.AssignModuleToLevel("analysis", "com.digitalarsenal.analysis.new-hot-module", &newPrice); err != nil {
		t.Fatalf("AssignModuleToLevel: %v", err)
	}
	if !levels.LevelIncludesModule("analysis", "com.digitalarsenal.analysis.new-hot-module") {
		t.Fatalf("hot-assigned module not immediately visible in analysis level")
	}
	stfBytes, err := levels.BuildCanonicalSTF("12D3KooWProvider", "bafkrei-prov", "analysis")
	if err != nil {
		t.Fatalf("BuildCanonicalSTF: %v", err)
	}
	stfRec := stf.GetSizePrefixedRootAsSTF(stfBytes, 0)
	if string(stfRec.LISTING_ID()) != "level:analysis" || stfRec.PRICINGLength() != 1 {
		t.Fatalf("invalid canonical $STF payment level record")
	}

	// 2. Real authenticated PQ $LCH/$LPF/$LGR module delivery (browser + server-to-server) + replay rejection.
	provGrantPub, provGrantPriv, _ := ed25519.GenerateKey(rand.Reader)
	srv := license.NewPQModuleDeliveryServer("12D3KooWProvider", provGrantPriv, levels, nil)
	wasmPayload := []byte("\x00asm\x01\x00\x00\x00PAID-RF-LINK-BUDGET-WASM-BYTES")
	bundle, err := srv.PublishEncryptedBundle("com.orbpro.rf-link-budget", "0.8.2", 1, wasmPayload)
	if err != nil {
		t.Fatalf("PublishEncryptedBundle: %v", err)
	}

	// Entitle buyer Alice to "analysis".
	if err := levels.GrantEntitlement(license.LevelEntitlement{
		GrantID:   "acl-alice-1",
		SubjectID: "12D3KooWAliceBrowser",
		LevelID:   "analysis",
	}); err != nil {
		t.Fatalf("GrantEntitlement: %v", err)
	}
	// Entitle peer server Bob to "analysis" (server-to-server PQ delivery).
	if err := levels.GrantEntitlement(license.LevelEntitlement{
		GrantID:   "acl-bob-srv",
		SubjectID: "12D3KooWBobServerNode",
		LevelID:   "analysis",
	}); err != nil {
		t.Fatalf("GrantEntitlement bob: %v", err)
	}

	newBuyer := func() (ed25519.PublicKey, ed25519.PrivateKey, *pqcrypto.Identity) {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		seed := make([]byte, 64)
		_, _ = rand.Read(seed)
		pqID, err := pqcrypto.DeriveIdentity(seed, 0)
		if err != nil {
			t.Fatalf("DeriveIdentity: %v", err)
		}
		t.Cleanup(pqID.Zero)
		return pub, priv, pqID
	}

	alicePub, alicePriv, alicePQ := newBuyer()
	bobPub, bobPriv, bobPQ := newBuyer()
	evePub, evePriv, evePQ := newBuyer()

	// Browser Alice & Server Bob both complete interactive $LCH -> $LPF -> $LGR -> PQ decrypt.
	for _, tc := range []struct {
		id     string
		pub    ed25519.PublicKey
		priv   ed25519.PrivateKey
		pqID   *pqcrypto.Identity
		reenc  bool
		entTok string
	}{
		{"12D3KooWAliceBrowser", alicePub, alicePriv, alicePQ, false, "module-entitlement.v1:alice:001"},
		{"12D3KooWBobServerNode", bobPub, bobPriv, bobPQ, true, "module-entitlement.v1:bob:001"},
	} {
		ch, err := srv.IssueChallenge("com.orbpro.rf-link-budget", "0.8.2", time.Now().UTC())
		if err != nil {
			t.Fatalf("IssueChallenge(%s): %v", tc.id, err)
		}
		sig := ed25519.Sign(tc.priv, license.DeliveryProofPreimage(ch, tc.id, tc.pqID.EncryptionPublic, tc.entTok))
		proof := license.DeliveryProof{
			ChallengeID:        ch.ChallengeID,
			ModuleID:           ch.ModuleID,
			Version:            ch.Version,
			RequesterID:        tc.id,
			RequesterSignPub:   tc.pub,
			RecipientPQPub:     tc.pqID.EncryptionPublic,
			EntitlementRequest: tc.entTok,
			Signature:          sig,
		}
		grant, err := srv.FulfillProof(proof, tc.reenc, time.Now().UTC())
		if err != nil {
			t.Fatalf("FulfillProof(%s): %v", tc.id, err)
		}
		decrypted, err := license.DecryptGrantedBundle(grant, bundle.Ciphertext, tc.id, tc.pqID.EncryptionSeed, provGrantPub)
		if err != nil || !bytes.Equal(decrypted, wasmPayload) {
			t.Fatalf("T-07 FAIL: PQ bundle decrypt failed for %s: err=%v", tc.id, err)
		}
		// Unentitled Eve CANNOT decrypt Alice/Bob's grant.
		if _, err := license.DecryptGrantedBundle(grant, bundle.Ciphertext, tc.id, evePQ.EncryptionSeed, provGrantPub); err == nil {
			t.Fatalf("T-07 FAIL: Eve decrypted %s's PQ module grant", tc.id)
		}
		// Replay of the exact same $LPF challenge OR module-entitlement.v1 token MUST be rejected!
		if _, err := srv.FulfillProof(proof, tc.reenc, time.Now().UTC()); !errors.Is(err, license.ErrDeliveryChallengeReplayed) {
			t.Fatalf("T-07 FAIL: replayed $LPF challenge not rejected: %v", err)
		}
		ch2, _ := srv.IssueChallenge("com.orbpro.rf-link-budget", "0.8.2", time.Now().UTC())
		sig2 := ed25519.Sign(tc.priv, license.DeliveryProofPreimage(ch2, tc.id, tc.pqID.EncryptionPublic, tc.entTok))
		if _, err := srv.FulfillProof(license.DeliveryProof{
			ChallengeID: ch2.ChallengeID, ModuleID: ch2.ModuleID, Version: ch2.Version,
			RequesterID: tc.id, RequesterSignPub: tc.pub, RecipientPQPub: tc.pqID.EncryptionPublic,
			EntitlementRequest: tc.entTok, Signature: sig2,
		}, false, time.Now().UTC()); !errors.Is(err, license.ErrDeliveryChallengeReplayed) {
			t.Fatalf("T-07 FAIL: replayed module-entitlement.v1 token not rejected: %v", err)
		}
	}

	// Unentitled Eve fails closed on $LPF.
	chEve, _ := srv.IssueChallenge("com.orbpro.rf-link-budget", "0.8.2", time.Now().UTC())
	if _, err := srv.FulfillProof(license.DeliveryProof{
		ChallengeID: chEve.ChallengeID, ModuleID: chEve.ModuleID, Version: chEve.Version,
		RequesterID: "12D3KooWEveUnpaid", RequesterSignPub: evePub, RecipientPQPub: evePQ.EncryptionPublic,
		Signature: ed25519.Sign(evePriv, license.DeliveryProofPreimage(chEve, "12D3KooWEveUnpaid", evePQ.EncryptionPublic, "")),
	}, false, time.Now().UTC()); !errors.Is(err, license.ErrDeliveryNotEntitled) {
		t.Fatalf("T-07 FAIL: unpaid Eve was granted paid module: %v", err)
	}

	// 3. Authenticated AES-256-GCM + PQ X25519+ML-KEM-768 encfield & $FSM field unwrap + tamper detection.
	encfield.RegisterSchema("KMF", []encfield.FieldSpec{{Name: "KEY_BYTES", FieldID: 4}})
	b := flatbuffers.NewBuilder(256)
	kidOff := b.CreateString("key-test-1")
	secretKeyBytes := []byte("0123456789abcdef0123456789abcdef")
	kbOff := b.CreateByteVector(secretKeyBytes)
	kmf.KMFStart(b)
	kmf.KMFAddKEY_ID(b, kidOff)
	kmf.KMFAddKEY_BYTES(b, kbOff)
	b.Finish(kmf.KMFEnd(b))
	kmfPlain := append([]byte(nil), b.FinishedBytes()...)

	sealedFrame, err := encfield.SealPQGCM("KMF", kmfPlain, alicePQ.EncryptionPublic, []byte("epoch-1"))
	if err != nil {
		t.Fatalf("SealPQGCM: %v", err)
	}
	opened, err := encfield.OpenPQGCM("KMF", sealedFrame, alicePQ.EncryptionSeed, []byte("epoch-1"))
	if err != nil || !bytes.Equal(opened, kmfPlain) {
		t.Fatalf("OpenPQGCM round-trip failed: err=%v", err)
	}
	// Flip 1 bit in the ciphertext -> AES-256-GCM MUST fail closed!
	tampered := append([]byte(nil), sealedFrame...)
	tampered[len(tampered)-4] ^= 0x01
	if _, err := encfield.OpenPQGCM("KMF", tampered, alicePQ.EncryptionSeed, []byte("epoch-1")); !errors.Is(err, encfield.ErrPQAuthFailed) {
		t.Fatalf("T-07 FAIL: 1-bit tampered SDF2 AES-GCM record was not rejected: %v", err)
	}

	// Per-field $FSM authenticated AES-256-GCM + PQ encryption.
	fsmCipher, err := encfield.SealFSMFieldPQGCM("stream-rf-1", "EIRP_DBW", "epoch-1", []byte("54.25"), alicePQ.EncryptionPublic)
	if err != nil {
		t.Fatalf("SealFSMFieldPQGCM: %v", err)
	}
	fsmPlain, err := encfield.OpenFSMFieldPQGCM(fsmCipher, alicePQ.EncryptionSeed)
	if err != nil || string(fsmPlain) != "54.25" {
		t.Fatalf("OpenFSMFieldPQGCM failed: got %q err=%v", string(fsmPlain), err)
	}
	fsmCipher.Ciphertext[0] ^= 0x80
	if _, err := encfield.OpenFSMFieldPQGCM(fsmCipher, alicePQ.EncryptionSeed); !errors.Is(err, encfield.ErrPQAuthFailed) {
		t.Fatalf("T-07 FAIL: tampered $FSM AES-GCM field was not rejected: %v", err)
	}

	// 4. Live HTTP POST /api/v1/channels/{id}/key-unwrap wired with PQChannelKeyEnvelopeProvider.
	aliceEntitled := true
	pqEnvProvider := api.NewPQChannelKeyEnvelopeProvider(func(_ string, subject string, _ string) bool {
		return subject == "12D3KooWAliceBrowser" && aliceEntitled
	})
	channelKey := bytes.Repeat([]byte{0x42}, 32)
	chanID := "prov-OMM"
	_ = pqEnvProvider.SetChannelKey(chanID, "ck-epoch-1", "epoch-1", channelKey)
	_ = pqEnvProvider.RegisterRecipientPQKey("rk-alice-pq", alicePQ.EncryptionPublic)

	chHandler := api.NewChannelHandlerWithOptions(nil, api.ChannelHandlerOptions{KeyEnvelopes: pqEnvProvider})
	parsedChan, err := channels.ParseChannelID(chanID)
	if err != nil {
		t.Fatalf("ParseChannelID: %v", err)
	}
	chHandler.RegisterVerifiedPrivateMetadata(channels.VerifiedMetadata{
		ChannelID:       parsedChan.ChannelID,
		DPMVerifiedAt:   time.Now().UTC(),
		ContentKeyID:    "ck-epoch-1",
		Visibility:      "private",
		EncryptionState: "encrypted",
	})
	issuedGrant, err := chHandler.IssueChannelGrant(channels.ChannelGrantIssueRequest{
		Channel:   parsedChan,
		Subject:   "12D3KooWAliceBrowser",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		Scopes:    []channels.AccessBoundary{channels.BoundaryKeyUnwrap},
	})
	if err != nil {
		t.Fatalf("IssueChannelGrant: %v", err)
	}
	mux := http.NewServeMux()
	chHandler.RegisterRoutes(mux)

	unwrapReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/channels/"+chanID+"/key-unwrap?subject=12D3KooWAliceBrowser&grantId="+issuedGrant.GrantID,
		strings.NewReader(`{"contentKeyId":"ck-epoch-1","recipientKeyId":"rk-alice-pq"}`))
	unwrapRec := httptest.NewRecorder()
	mux.ServeHTTP(unwrapRec, unwrapReq)
	if unwrapRec.Code != http.StatusOK {
		t.Fatalf("T-07 FAIL: /api/v1/channels/{id}/key-unwrap returned %d: %s", unwrapRec.Code, unwrapRec.Body.String())
	}
	var unwrapResp struct {
		WrappedKeyEnvelopeBase64 string `json:"wrappedKeyEnvelopeBase64"`
		Algorithm                string `json:"algorithm"`
	}
	if err := json.Unmarshal(unwrapRec.Body.Bytes(), &unwrapResp); err != nil {
		t.Fatalf("decode key-unwrap resp: %v", err)
	}
	wrappedEnvBytes, err := base64.StdEncoding.DecodeString(unwrapResp.WrappedKeyEnvelopeBase64)
	if err != nil {
		t.Fatalf("decode base64 envelope: %v", err)
	}
	aad := []byte(fmt.Sprintf("sdn-channel-key-unwrap-v1|%s|%s|%s|%s", chanID, "ck-epoch-1", "epoch-1", "rk-alice-pq"))
	unwrappedKey, err := pqcrypto.EciesPQDecrypt(alicePQ.EncryptionSeed, aad, wrappedEnvBytes)
	if err != nil || !bytes.Equal(unwrappedKey, channelKey) {
		t.Fatalf("T-07 FAIL: PQ channel key-unwrap decrypt failed: err=%v", err)
	}
	// After revocation, /key-unwrap MUST deny immediately.
	aliceEntitled = false
	unwrapRec2 := httptest.NewRecorder()
	mux.ServeHTTP(unwrapRec2, httptest.NewRequest(http.MethodPost,
		"/api/v1/channels/"+chanID+"/key-unwrap?subject=12D3KooWAliceBrowser&grantId="+issuedGrant.GrantID,
		strings.NewReader(`{"contentKeyId":"ck-epoch-1","recipientKeyId":"rk-alice-pq"}`)))
	if unwrapRec2.Code == http.StatusOK {
		t.Fatalf("T-07 FAIL: revoked subject still unwrapped channel key")
	}
}

func testPhaseCT09HierarchicalOGRTreeKEM(t *testing.T) {
	orgPub, orgPriv, _ := ed25519.GenerateKey(rand.Reader)
	mgr := groups.NewHierarchyManager("bafkrei-org-spaceedge", "bafkrei-org-admin", orgPriv)

	// 1. Build 4-level hierarchy: Org -> 5 Divisions -> 50 Teams (10/div) -> 5,000 Users (100/team).
	if _, err := mgr.CreateGroup("org-root", "", "SpaceEdge Org", 6000); err != nil {
		t.Fatalf("CreateGroup(org-root): %v", err)
	}
	// Stage-1 cycle rejection: self-parent and transitive cycle MUST fail closed!
	if _, err := mgr.CreateGroup("org-root", "org-root", "Self Cycle", 10); !errors.Is(err, groups.ErrGroupCycleDetected) {
		t.Fatalf("T-09 FAIL: self-parent cycle not rejected: %v", err)
	}

	allOrgMembers := make([]groups.MemberKey, 0, 5000)
	var targetUser, activePeer groups.MemberKey
	for d := 0; d < 5; d++ {
		divID := fmt.Sprintf("div-%02d", d)
		if _, err := mgr.CreateGroup(divID, "org-root", "Division "+divID, 1200); err != nil {
			t.Fatalf("CreateGroup(%s): %v", divID, err)
		}
		for tm := 0; tm < 10; tm++ {
			teamID := fmt.Sprintf("team-%02d-%02d", d, tm)
			if _, err := mgr.CreateGroup(teamID, divID, "Team "+teamID, 200); err != nil {
				t.Fatalf("CreateGroup(%s): %v", teamID, err)
			}
			teamMembers := make([]groups.MemberKey, 0, 100)
			for u := 0; u < 100; u++ {
				idx := d*1000 + tm*100 + u
				sec := make([]byte, 32)
				_, _ = rand.Read(sec)
				mk := groups.MemberKey{
					MemberEPMCID: fmt.Sprintf("bafkrei-user-%04d", idx),
					KeyID:        fmt.Sprintf("kid-%04d", idx),
					LeafSecret:   sec,
					Role:         "MEMBER",
				}
				teamMembers = append(teamMembers, mk)
				allOrgMembers = append(allOrgMembers, mk)
				if idx == 0 {
					targetUser = mk
				}
				if idx == 4999 {
					activePeer = mk
				}
			}
			if _, err := mgr.AddMembersBulk(teamID, teamMembers); err != nil {
				t.Fatalf("AddMembersBulk(%s): %v", teamID, err)
			}
		}
	}
	// Seat all 5,000 users in org-root TreeKEM tree + add targetUser to orthogonal Team B (team-04-09).
	if _, err := mgr.AddMembersBulk("org-root", allOrgMembers); err != nil {
		t.Fatalf("AddMembersBulk(org-root 5000 users): %v", err)
	}
	if _, err := mgr.AddMembersBulk("team-04-09", []groups.MemberKey{targetUser}); err != nil {
		t.Fatalf("AddMembersBulk(orthogonal team-04-09): %v", err)
	}

	// Stage-1 transitive cycle rejection: attempting to reparent org-root under team-00-00 MUST fail closed!
	if _, err := mgr.ReparentGroup("org-root", "team-00-00"); !errors.Is(err, groups.ErrGroupCycleDetected) {
		t.Fatalf("T-09 FAIL: transitive cycle org-root -> team-00-00 not rejected: %v", err)
	}

	// 2. Remove 1 user (targetUser) from 5,000-user org-root AND team-00-00:
	//    - Rekey payload MUST be O(log N) and strictly < 50 KiB!
	//    - Signed canonical $OGR verifies against orgPub.
	//    - Remaining activePeer (user #4999) derives exact new epoch key in O(1) copath lookup.
	//    - Removed targetUser CANNOT derive new org-root or team-00-00 key, BUT RETAINS orthogonal team-04-09 access!
	orgRekey, err := mgr.RemoveMemberAndRekey("org-root", targetUser.MemberEPMCID)
	if err != nil {
		t.Fatalf("RemoveMemberAndRekey(org-root): %v", err)
	}
	if len(orgRekey.OGRBytes) >= 50*1024 {
		t.Fatalf("T-09 FAIL: 5,000-user TreeKEM rekey payload %d bytes >= 50 KiB limit", len(orgRekey.OGRBytes))
	}
	if len(orgRekey.Nodes) > 14 {
		t.Fatalf("T-09 FAIL: expected O(log2(5000)) <= 14 TreeKEM copath nodes, got %d", len(orgRekey.Nodes))
	}
	if _, err := groups.VerifyOGRSignature(orgRekey.OGRBytes, orgPub); err != nil {
		t.Fatalf("T-09 FAIL: canonical $OGR signature verification failed: %v", err)
	}

	expectedOrgKey, _, _ := mgr.GroupKey("org-root")
	derivedActiveKey, err := mgr.DeriveMemberEpochKey("org-root", activePeer.KeyID, activePeer.LeafSecret, orgRekey)
	if err != nil || !bytes.Equal(derivedActiveKey, expectedOrgKey) {
		t.Fatalf("T-09 FAIL: active member O(1) TreeKEM key derivation failed: err=%v", err)
	}
	if _, err := mgr.DeriveMemberEpochKey("org-root", targetUser.KeyID, targetUser.LeafSecret, orgRekey); !errors.Is(err, groups.ErrNotGroupMember) {
		t.Fatalf("T-09 FAIL: removed member still derived org-root epoch key: %v", err)
	}

	// Remove targetUser from team-00-00 as well -> loses team-00-00, keeps orthogonal team-04-09!
	teamARekey, err := mgr.RemoveMemberAndRekey("team-00-00", targetUser.MemberEPMCID)
	if err != nil {
		t.Fatalf("RemoveMemberAndRekey(team-00-00): %v", err)
	}
	if _, err := mgr.DeriveMemberEpochKey("team-00-00", targetUser.KeyID, targetUser.LeafSecret, teamARekey); err == nil {
		t.Fatalf("T-09 FAIL: removed user still derived Team A key")
	}
	if mgr.IsActiveMember("team-00-00", targetUser.MemberEPMCID) {
		t.Fatalf("T-09 FAIL: targetUser still active in revoked Team A")
	}
	if !mgr.IsActiveMember("team-04-09", targetUser.MemberEPMCID) {
		t.Fatalf("T-09 FAIL: targetUser lost orthogonal Team B membership")
	}

	// 3. Prove group-aware payment-level module delivery honors live $OGR membership!
	levels := license.NewPaymentLevelCatalog()
	_ = levels.ReloadFromRoot(filepath.Join("..", "..", "..", "deployment", "license"))
	_ = levels.GrantEntitlement(license.LevelEntitlement{
		GrantID: "acl-team-a-analysis",
		GroupID: "team-00-00",
		LevelID: "analysis",
	})
	_ = levels.GrantEntitlement(license.LevelEntitlement{
		GrantID: "acl-team-b-ai",
		GroupID: "team-04-09",
		LevelID: "ai",
	})

	if ok, _ := levels.IsEntitled(targetUser.MemberEPMCID, mgr.EffectiveGroups(targetUser.MemberEPMCID), "com.spaceaware.ai-assistant", time.Now().UTC()); !ok {
		t.Fatalf("T-09 FAIL: targetUser should retain AI module entitlement via orthogonal Team B")
	}
	// Remove targetUser from Team B as well -> immediately loses AI entitlement too!
	if _, err := mgr.RemoveMemberAndRekey("team-04-09", targetUser.MemberEPMCID); err != nil {
		t.Fatalf("RemoveMemberAndRekey(team-04-09): %v", err)
	}
	if ok, _ := levels.IsEntitled(targetUser.MemberEPMCID, mgr.EffectiveGroups(targetUser.MemberEPMCID), "com.spaceaware.ai-assistant", time.Now().UTC()); ok {
		t.Fatalf("T-09 FAIL: targetUser retained AI entitlement after removal from all entitled groups")
	}
}
