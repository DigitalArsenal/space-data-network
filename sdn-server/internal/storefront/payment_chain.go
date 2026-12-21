package storefront

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// ChainVerifier verifies a cryptocurrency transaction on a specific blockchain.
type ChainVerifier interface {
	// VerifyTransaction checks whether the transaction identified by TxHash
	// has been confirmed on chain with sufficient confirmations, and reports
	// the transaction's actual on-chain recipient, sender, amount, and asset
	// identity. Callers (validateVerifiedCryptoPayment) compare every one of
	// these fields against the buyer's signed payment intent and fail closed
	// if the verifier could not determine one of them — a verifier must never
	// leave an identity field blank just because confirming the tx hash was
	// easier than fully decoding it.
	VerifyTransaction(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error)

	// Chain returns the chain identifier (e.g., "ethereum", "solana", "bitcoin").
	Chain() string
}

// ChainConfig holds RPC endpoint and confirmation settings for one blockchain.
type ChainConfig struct {
	RPCURL                string
	RequiredConfirmations uint64
}

// --- JSON-RPC helpers ---

type jsonRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int         `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcCall(ctx context.Context, client *http.Client, rpcURL, method string, params interface{}) (json.RawMessage, error) {
	body, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal rpc request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("build rpc request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("rpc request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read rpc response: %w", err)
	}

	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("unmarshal rpc response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}

	return rpcResp.Result, nil
}

// parseHexUint64 parses a "0x"-prefixed (or bare) hex string into a uint64.
// It is used both for compact values (block numbers) and 32-byte
// left-zero-padded ABI-encoded values (ERC-20 Transfer log data): leading
// zeros do not affect the result, and a value that does not fit in 64 bits
// returns an error instead of silently truncating/wrapping — callers must
// treat that as a verification failure, never as "close enough".
func parseHexUint64(hexStr string) (uint64, error) {
	hexStr = strings.TrimPrefix(hexStr, "0x")
	hexStr = strings.TrimPrefix(hexStr, "0X")
	if hexStr == "" {
		return 0, nil
	}
	var val uint64
	_, err := fmt.Sscanf(hexStr, "%x", &val)
	return val, err
}

// parseHexBigInt parses a "0x"-prefixed (or bare) hex string into an arbitrary-
// precision non-negative *big.Int, preventing uint64 overflow above 18.44 ETH
// (2^64-1 wei) or large ERC-20 uint256 token transfers (#248, #3359).
func parseHexBigInt(hexStr string) (*big.Int, error) {
	s := strings.TrimSpace(hexStr)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	if s == "" {
		return big.NewInt(0), nil
	}
	val, ok := new(big.Int).SetString(s, 16)
	if !ok || val.Sign() < 0 {
		return nil, fmt.Errorf("invalid hex uint256 %q", hexStr)
	}
	return val, nil
}

// parseDecimalBigInt parses a base-10 non-negative integer string into *big.Int.
func parseDecimalBigInt(dec string) (*big.Int, error) {
	s := strings.TrimSpace(dec)
	if s == "" {
		return big.NewInt(0), nil
	}
	val, ok := new(big.Int).SetString(s, 10)
	if !ok || val.Sign() < 0 {
		return nil, fmt.Errorf("invalid decimal integer %q", dec)
	}
	return val, nil
}
// addressFromTopic extracts a 20-byte EVM address from a 32-byte
// left-zero-padded log topic (as used for indexed `address` event
// parameters, e.g. ERC-20 Transfer's `from`/`to`).
func addressFromTopic(topic string) string {
	topic = strings.TrimPrefix(topic, "0x")
	topic = strings.TrimPrefix(topic, "0X")
	if len(topic) < 40 {
		return ""
	}
	return "0x" + strings.ToLower(topic[len(topic)-40:])
}

// --- Ethereum ---

// erc20TransferTopic is keccak256("Transfer(address,address,uint256)"), the
// topic0 every ERC-20 Transfer log carries.
const erc20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// EthereumVerifier verifies Ethereum transactions via JSON-RPC
// (eth_getTransactionReceipt + eth_blockNumber + eth_getTransactionByHash).
type EthereumVerifier struct {
	rpcURL        string
	confirmations uint64
	client        *http.Client
}

// NewEthereumVerifier creates a verifier for Ethereum-compatible chains.
func NewEthereumVerifier(cfg ChainConfig) *EthereumVerifier {
	confs := cfg.RequiredConfirmations
	if confs == 0 {
		confs = 12
	}
	return &EthereumVerifier{
		rpcURL:        cfg.RPCURL,
		confirmations: confs,
		client:        &http.Client{Timeout: 30 * time.Second},
	}
}

func (v *EthereumVerifier) Chain() string { return "ethereum" }

type ethLog struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

type ethTransactionReceipt struct {
	Status      string   `json:"status"`
	BlockNumber string   `json:"blockNumber"`
	From        string   `json:"from"`
	To          string   `json:"to"`
	Logs        []ethLog `json:"logs"`
}

type ethTransaction struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Value string `json:"value"`
}

func (v *EthereumVerifier) VerifyTransaction(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error) {
	if v.rpcURL == "" {
		return &CryptoPaymentResult{Verified: false, Error: "ethereum RPC URL not configured"}, nil
	}

	// eth_getTransactionReceipt
	receiptRaw, err := rpcCall(ctx, v.client, v.rpcURL, "eth_getTransactionReceipt", []interface{}{req.TxHash})
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("eth_getTransactionReceipt: %v", err)}, nil
	}
	if string(receiptRaw) == "null" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction not found or not yet mined"}, nil
	}

	var receipt ethTransactionReceipt
	if err := json.Unmarshal(receiptRaw, &receipt); err != nil || receipt.BlockNumber == "" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction not found or not yet mined"}, nil
	}
	if receipt.Status != "0x1" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction reverted"}, nil
	}

	txBlock, err := parseHexUint64(receipt.BlockNumber)
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("invalid block number: %v", err)}, nil
	}

	// eth_blockNumber
	blockRaw, err := rpcCall(ctx, v.client, v.rpcURL, "eth_blockNumber", []interface{}{})
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("eth_blockNumber: %v", err)}, nil
	}
	var blockHex string
	if err := json.Unmarshal(blockRaw, &blockHex); err != nil {
		return &CryptoPaymentResult{Verified: false, Error: "invalid block number response"}, nil
	}
	currentBlock, err := parseHexUint64(blockHex)
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("invalid current block: %v", err)}, nil
	}

	if currentBlock < txBlock {
		return &CryptoPaymentResult{Verified: false, Error: "block number inconsistency"}, nil
	}
	confirmations := currentBlock - txBlock
	if confirmations < v.confirmations {
		return &CryptoPaymentResult{
			Verified:          false,
			ConfirmationBlock: txBlock,
			Error:             fmt.Sprintf("insufficient confirmations: %d/%d", confirmations, v.confirmations),
		}, nil
	}

	// eth_getTransactionByHash — needed for the native ETH value, which the
	// receipt does not carry.
	txRaw, err := rpcCall(ctx, v.client, v.rpcURL, "eth_getTransactionByHash", []interface{}{req.TxHash})
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("eth_getTransactionByHash: %v", err)}, nil
	}
	if string(txRaw) == "null" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction not found"}, nil
	}
	var tx ethTransaction
	if err := json.Unmarshal(txRaw, &tx); err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("parse transaction: %v", err)}, nil
	}

	result := &CryptoPaymentResult{
		Verified:          true,
		Chain:             "ethereum",
		ConfirmationBlock: txBlock,
		CurrentBlock:      currentBlock,
		Confirmations:     confirmations,
	}
	if sender := strings.TrimSpace(tx.From); sender != "" {
		result.SenderAddress = strings.ToLower(sender)
	}

	// The caller's claimed asset contract (if any) selects which on-chain
	// evidence we trust: a token payment must show up as a matching ERC-20
	// Transfer log; we do not fall back to treating an unrelated stray log as
	// the payment, and we do not fall back to the native value either, since
	// that would let a caller claiming a token contract get "verified" off
	// of an incidental/zero-value native transfer. Whatever this function
	// returns is re-checked against the buyer's signed intent by
	// validateVerifiedCryptoPayment, so a caller cannot gain anything by
	// lying here — it can only steer verification toward on-chain evidence
	// that either matches the intent (and is legitimately paid) or doesn't
	// (and is rejected).
	wantContract := normalizePaymentContract(req.AssetContract, "ethereum")
	if wantContract != "" {
		wantRecipient := strings.ToLower(strings.TrimSpace(req.RecipientAddress))
		transfer, ok, err := sumERC20Transfers(receipt.Logs, wantContract, wantRecipient)
		if err != nil {
			return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("invalid token transfer amount: %v", err)}, nil
		}
		if !ok {
			return &CryptoPaymentResult{Verified: false, Error: "no matching token transfer found in transaction logs"}, nil
		}
		result.NativeAsset = false
		result.AssetContract = transfer.contract
		result.RecipientAddress = transfer.to
		if transfer.from != "" {
			result.SenderAddress = transfer.from
		}
		result.AmountExact = transfer.total.String()
		if transfer.total.IsUint64() {
			result.Amount = transfer.total.Uint64()
		}
		return result, nil
	}

	result.NativeAsset = true
	result.Asset = "eth"
	if to := strings.TrimSpace(tx.To); to != "" {
		result.RecipientAddress = strings.ToLower(to)
	}
	amountBig, err := parseHexBigInt(tx.Value)
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("invalid transaction value: %v", err)}, nil
	}
	result.AmountExact = amountBig.String()
	if amountBig.IsUint64() {
		result.Amount = amountBig.Uint64()
	}

	return result, nil
}

type erc20TransferSum struct {
	contract string
	from     string
	to       string
	total    *big.Int
}

// sumERC20Transfers scans ALL receipt logs for Transfer(address,address,uint256)
// events emitted by wantContract (and paying wantRecipient when non-empty) and
// sums their exact arbitrary-precision uint256 amounts (#248, #3359).
func sumERC20Transfers(logs []ethLog, wantContract, wantRecipient string) (erc20TransferSum, bool, error) {
	total := big.NewInt(0)
	var firstFrom, matchedTo string
	matched := false
	for _, l := range logs {
		if len(l.Topics) < 3 {
			continue
		}
		if !strings.EqualFold(l.Topics[0], erc20TransferTopic) {
			continue
		}
		contract := normalizePaymentContract(l.Address, "ethereum")
		if contract == "" || contract != wantContract {
			continue
		}
		to := addressFromTopic(l.Topics[2])
		if to == "" {
			continue
		}
		if wantRecipient != "" && !strings.EqualFold(to, wantRecipient) {
			continue
		}
		amt, err := parseHexBigInt(l.Data)
		if err != nil {
			return erc20TransferSum{}, false, err
		}
		if matchedTo == "" {
			matchedTo = to
		}
		if !strings.EqualFold(to, matchedTo) {
			continue
		}
		if firstFrom == "" {
			firstFrom = addressFromTopic(l.Topics[1])
		}
		total.Add(total, amt)
		matched = true
	}
	if !matched {
		return erc20TransferSum{}, false, nil
	}
	return erc20TransferSum{
		contract: wantContract,
		from:     firstFrom,
		to:       matchedTo,
		total:    total,
	}, true, nil
}

// --- Solana ---

const solSystemProgramID = "11111111111111111111111111111111"

// SolanaVerifier verifies Solana transactions via JSON-RPC (getTransaction).
type SolanaVerifier struct {
	rpcURL string
	client *http.Client
}

// NewSolanaVerifier creates a verifier for Solana.
func NewSolanaVerifier(cfg ChainConfig) *SolanaVerifier {
	return &SolanaVerifier{
		rpcURL: cfg.RPCURL,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

func (v *SolanaVerifier) Chain() string { return "solana" }

type solTokenBalance struct {
	AccountIndex  int    `json:"accountIndex"`
	Mint          string `json:"mint"`
	Owner         string `json:"owner"`
	UiTokenAmount struct {
		Amount string `json:"amount"`
	} `json:"uiTokenAmount"`
}

type solInnerInstructionGroup struct {
	Index        int              `json:"index"`
	Instructions []solInstruction `json:"instructions"`
}

type solMeta struct {
	Err               interface{}                `json:"err"`
	PreTokenBalances  []solTokenBalance          `json:"preTokenBalances"`
	PostTokenBalances []solTokenBalance          `json:"postTokenBalances"`
	InnerInstructions []solInnerInstructionGroup `json:"innerInstructions"`
}

type solParsedInstructionInfo struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Lamports    uint64 `json:"lamports"`
}

type solParsedInstruction struct {
	Type string                   `json:"type"`
	Info solParsedInstructionInfo `json:"info"`
}

type solInstruction struct {
	ProgramID string                `json:"programId"`
	Parsed    *solParsedInstruction `json:"parsed"`
}

type solMessage struct {
	Instructions []solInstruction `json:"instructions"`
}

type solTransactionEnvelope struct {
	Message solMessage `json:"message"`
}

type solTransactionResult struct {
	Slot        uint64                  `json:"slot"`
	Meta        *solMeta                `json:"meta"`
	Transaction *solTransactionEnvelope `json:"transaction"`
}

func (v *SolanaVerifier) VerifyTransaction(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error) {
	if v.rpcURL == "" {
		return &CryptoPaymentResult{Verified: false, Error: "solana RPC URL not configured"}, nil
	}

	params := []interface{}{
		req.TxHash,
		map[string]interface{}{
			"commitment":                     "finalized",
			"maxSupportedTransactionVersion": 0,
			"encoding":                       "jsonParsed",
		},
	}
	resultRaw, err := rpcCall(ctx, v.client, v.rpcURL, "getTransaction", params)
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("getTransaction: %v", err)}, nil
	}
	if string(resultRaw) == "null" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction not found"}, nil
	}

	var tx solTransactionResult
	if err := json.Unmarshal(resultRaw, &tx); err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("parse transaction: %v", err)}, nil
	}
	if tx.Meta == nil {
		return &CryptoPaymentResult{Verified: false, Error: "transaction metadata missing"}, nil
	}
	if tx.Meta.Err != nil {
		return &CryptoPaymentResult{Verified: false, Error: "transaction failed on chain"}, nil
	}

	result := &CryptoPaymentResult{
		Verified:          true,
		Chain:             "solana",
		ConfirmationBlock: tx.Slot,
	}

	// Same non-fallback discipline as the Ethereum verifier: a claimed mint
	// selects the SPL balance-delta evidence we trust; we never substitute
	// native-SOL movement for a claimed token payment.
	wantMint := strings.TrimSpace(req.AssetContract)
	wantRecipient := strings.TrimSpace(req.RecipientAddress)
	if wantMint != "" {
		recipientOwner, senderOwner, amountBig, ok := findSPLTransfer(tx.Meta, wantMint, wantRecipient)
		if !ok {
			return &CryptoPaymentResult{Verified: false, Error: "no matching token transfer found in transaction"}, nil
		}
		result.NativeAsset = false
		result.AssetContract = wantMint
		result.RecipientAddress = recipientOwner
		result.SenderAddress = senderOwner
		result.AmountExact = amountBig.String()
		if amountBig.IsUint64() {
			result.Amount = amountBig.Uint64()
		}
		return result, nil
	}

	if tx.Transaction == nil {
		return &CryptoPaymentResult{Verified: false, Error: "transaction message missing"}, nil
	}
	allInstrs := make([]solInstruction, 0, len(tx.Transaction.Message.Instructions))
	allInstrs = append(allInstrs, tx.Transaction.Message.Instructions...)
	for _, grp := range tx.Meta.InnerInstructions {
		allInstrs = append(allInstrs, grp.Instructions...)
	}
	source, destination, lamportsBig, ok := sumSystemTransfers(allInstrs, wantRecipient)
	if !ok {
		return &CryptoPaymentResult{Verified: false, Error: "no native SOL transfer instruction found"}, nil
	}
	result.NativeAsset = true
	result.Asset = "sol"
	result.RecipientAddress = destination
	result.SenderAddress = source
	result.AmountExact = lamportsBig.String()
	if lamportsBig.IsUint64() {
		result.Amount = lamportsBig.Uint64()
	}
	return result, nil
}

// sumSystemTransfers sums all parsed System Program transfers (including CPI
// innerInstructions) paying wantRecipient (or the first destination when empty).
func sumSystemTransfers(instructions []solInstruction, wantRecipient string) (source, destination string, lamports *big.Int, ok bool) {
	total := big.NewInt(0)
	matched := false
	for _, instr := range instructions {
		if instr.ProgramID != solSystemProgramID || instr.Parsed == nil {
			continue
		}
		if instr.Parsed.Type != "transfer" && instr.Parsed.Type != "transferWithSeed" {
			continue
		}
		dest := strings.TrimSpace(instr.Parsed.Info.Destination)
		if dest == "" {
			continue
		}
		if wantRecipient != "" && dest != wantRecipient {
			continue
		}
		if destination == "" {
			destination = dest
		}
		if dest != destination {
			continue
		}
		if source == "" {
			source = instr.Parsed.Info.Source
		}
		total.Add(total, new(big.Int).SetUint64(instr.Parsed.Info.Lamports))
		matched = true
	}
	if !matched {
		return "", "", nil, false
	}
	return source, destination, total, true
}

// findSPLTransfer correlates pre/post SPL token balances for wantMint and sums
// exact big.Int net positive deltas for wantRecipient (or the largest positive
// owner when wantRecipient is empty).
func findSPLTransfer(meta *solMeta, wantMint, wantRecipient string) (recipientOwner string, senderOwner string, amount *big.Int, ok bool) {
	type balance struct {
		pre, post *big.Int
		owner     string
	}
	byIndex := make(map[int]*balance)
	for _, b := range meta.PreTokenBalances {
		if b.Mint != wantMint {
			continue
		}
		amt, err := parseDecimalBigInt(b.UiTokenAmount.Amount)
		if err != nil {
			continue
		}
		byIndex[b.AccountIndex] = &balance{pre: amt, post: big.NewInt(0), owner: b.Owner}
	}
	for _, b := range meta.PostTokenBalances {
		if b.Mint != wantMint {
			continue
		}
		amt, err := parseDecimalBigInt(b.UiTokenAmount.Amount)
		if err != nil {
			continue
		}
		entry, exists := byIndex[b.AccountIndex]
		if !exists {
			entry = &balance{pre: big.NewInt(0), post: big.NewInt(0)}
			byIndex[b.AccountIndex] = entry
		}
		entry.post = amt
		if entry.owner == "" {
			entry.owner = b.Owner
		}
	}

	deltaByOwner := make(map[string]*big.Int)
	for _, b := range byIndex {
		if b.owner == "" {
			continue
		}
		delta := new(big.Int).Sub(b.post, b.pre)
		if delta.Sign() < 0 && senderOwner == "" {
			senderOwner = b.owner
		}
		if delta.Sign() > 0 {
			acc := deltaByOwner[b.owner]
			if acc == nil {
				acc = big.NewInt(0)
				deltaByOwner[b.owner] = acc
			}
			acc.Add(acc, delta)
		}
	}

	if wantRecipient != "" {
		if total, exists := deltaByOwner[wantRecipient]; exists && total.Sign() > 0 {
			return wantRecipient, senderOwner, total, true
		}
		return "", "", nil, false
	}
	var bestOwner string
	var bestAmt *big.Int
	for owner, total := range deltaByOwner {
		if bestAmt == nil || total.Cmp(bestAmt) > 0 {
			bestOwner = owner
			bestAmt = total
		}
	}
	if bestOwner == "" || bestAmt == nil || bestAmt.Sign() <= 0 {
		return "", "", nil, false
	}
	return bestOwner, senderOwner, bestAmt, true
}

// --- Bitcoin ---

// BitcoinVerifier verifies Bitcoin transactions via JSON-RPC (getrawtransaction).
// The RPC URL may include credentials: http://user:pass@host:8332
type BitcoinVerifier struct {
	rpcURL        string
	confirmations uint64
	client        *http.Client
}

// NewBitcoinVerifier creates a verifier for Bitcoin.
func NewBitcoinVerifier(cfg ChainConfig) *BitcoinVerifier {
	confs := cfg.RequiredConfirmations
	if confs == 0 {
		confs = 6
	}
	return &BitcoinVerifier{
		rpcURL:        cfg.RPCURL,
		confirmations: confs,
		client:        &http.Client{Timeout: 30 * time.Second},
	}
}

func (v *BitcoinVerifier) Chain() string { return "bitcoin" }

type btcScriptPubKey struct {
	Address   string   `json:"address"`
	Addresses []string `json:"addresses"`
}

type btcVout struct {
	Value        json.Number     `json:"value"`
	ScriptPubKey btcScriptPubKey `json:"scriptPubKey"`
}

type btcRawTransaction struct {
	Confirmations uint64    `json:"confirmations"`
	BlockHash     string    `json:"blockhash"`
	Vout          []btcVout `json:"vout"`
}

func (v *BitcoinVerifier) VerifyTransaction(ctx context.Context, req *CryptoPaymentRequest) (*CryptoPaymentResult, error) {
	if v.rpcURL == "" {
		return &CryptoPaymentResult{Verified: false, Error: "bitcoin RPC URL not configured"}, nil
	}

	resultRaw, err := rpcCall(ctx, v.client, v.rpcURL, "getrawtransaction", []interface{}{req.TxHash, true})
	if err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("getrawtransaction: %v", err)}, nil
	}

	var tx btcRawTransaction
	if err := json.Unmarshal(resultRaw, &tx); err != nil {
		return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("parse transaction: %v", err)}, nil
	}
	if tx.BlockHash == "" {
		return &CryptoPaymentResult{Verified: false, Error: "transaction not yet in a block"}, nil
	}
	if tx.Confirmations < v.confirmations {
		return &CryptoPaymentResult{
			Verified: false,
			Error:    fmt.Sprintf("insufficient confirmations: %d/%d", tx.Confirmations, v.confirmations),
		}, nil
	}

	// Bitcoin has no accounts and no non-BTC "asset contract" concept in this
	// codebase's payment model, so there is nothing to check beyond which
	// output (if any) actually pays the claimed recipient address. We
	// deliberately do not just take vout[0]: a transaction can have a
	// change output ahead of (or instead of) the payment output, so we scan
	// for the specific address and read its value, ignoring the rest.
	wantRecipient := strings.TrimSpace(req.RecipientAddress)
	if wantRecipient == "" {
		return &CryptoPaymentResult{Verified: false, Error: "recipient_address required to locate the paid output"}, nil
	}

	// Sum ALL outputs paying wantRecipient using exact decimal string satoshi
	// arithmetic (never float64 rounding, never stopping at the first vout).
	totalSats := big.NewInt(0)
	matched := false
	for _, out := range tx.Vout {
		addr := strings.TrimSpace(out.ScriptPubKey.Address)
		if addr == "" && len(out.ScriptPubKey.Addresses) > 0 {
			addr = strings.TrimSpace(out.ScriptPubKey.Addresses[0])
		}
		if addr == "" || addr != wantRecipient {
			continue
		}
		sats, err := decimalBTCToSatoshis(out.Value.String())
		if err != nil {
			return &CryptoPaymentResult{Verified: false, Error: fmt.Sprintf("invalid btc output value: %v", err)}, nil
		}
		totalSats.Add(totalSats, sats)
		matched = true
	}
	if !matched {
		return &CryptoPaymentResult{Verified: false, Error: "recipient address not found in transaction outputs"}, nil
	}
	res := &CryptoPaymentResult{
		Verified:          true,
		Chain:             "bitcoin",
		ConfirmationBlock: tx.Confirmations,
		NativeAsset:       true,
		Asset:             "btc",
		RecipientAddress:  wantRecipient,
		AmountExact:       totalSats.String(),
	}
	if totalSats.IsUint64() {
		res.Amount = totalSats.Uint64()
	}
	return res, nil
}

// decimalBTCToSatoshis converts an exact decimal BTC string (up to 8 decimal
// places, e.g. "0.00012345" or "21000000") to integer satoshis with zero
// floating-point rounding error (#248, #3359).
func decimalBTCToSatoshis(dec string) (*big.Int, error) {
	s := strings.TrimSpace(dec)
	if s == "" || strings.HasPrefix(s, "-") {
		return nil, fmt.Errorf("negative or empty btc amount %q", dec)
	}
	// Handle scientific notation occasionally emitted by JSON encoders (e.g. 1e-8).
	if strings.ContainsAny(s, "eE") {
		rat, ok := new(big.Rat).SetString(s)
		if !ok || rat.Sign() < 0 {
			return nil, fmt.Errorf("invalid btc amount %q", dec)
		}
		rat.Mul(rat, big.NewRat(100_000_000, 1))
		if !rat.IsInt() {
			return nil, fmt.Errorf("sub-satoshi precision in %q", dec)
		}
		return new(big.Int).Set(rat.Num()), nil
	}
	parts := strings.SplitN(s, ".", 2)
	whole, ok := new(big.Int).SetString(parts[0], 10)
	if !ok {
		return nil, fmt.Errorf("invalid whole btc %q", dec)
	}
	sats := new(big.Int).Mul(whole, big.NewInt(100_000_000))
	if len(parts) == 2 {
		fracStr := parts[1]
		if len(fracStr) > 8 {
			return nil, fmt.Errorf("more than 8 decimal places in btc amount %q", dec)
		}
		fracStr += strings.Repeat("0", 8-len(fracStr))
		frac, ok := new(big.Int).SetString(fracStr, 10)
		if !ok {
			return nil, fmt.Errorf("invalid fractional btc %q", dec)
		}
		sats.Add(sats, frac)
	}
	return sats, nil
}
