package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/ADJ"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/COT"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DVA"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/OPS"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/ORD"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/TRE"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/WRS"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gorilla/websocket"
	libp2p "github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/channelkeys"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/ecies"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/trust"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
)

// TestP2POpsConnectorsE2E verifies all Phase 0/2a generic SDN host connector
// upgrades for stack #3320 (Epic #3318):
//  1. PQ x25519-ml-kem-768 keyslot.unwrap + fail-closed classical rejection;
//  2. Secp256k1 & Ed25519 peers.SignGrant + FlatSQL $TNR/$TRE trust hydration;
//  3. epm.Service.HandlePNMEPM CID fetch, hash-mismatch rejection, and verified upsert;
//  4. channelkeys PQ X25519_MLKEM768 + KeyCommitment + RemoveMember forward secrecy + DeriveInviteKey;
//  5. /ws <-> HTTP publish fan-out and safe /spacedatanetwork/ops/<id>/clock topic subscriptions.
func TestP2POpsConnectorsE2E(t *testing.T) {
	// 1. PQ x25519-ml-kem-768 keyslot.unwrap + fail-closed classical isolation.
	pqSeed, pqPub, err := pqcrypto.GenerateHybrid()
	if err != nil {
		t.Fatalf("GenerateHybrid: %v", err)
	}
	nodeCtx := &modulert.NodeContext{
		KeySlots: map[string][]byte{
			"ops-wrap-pq": pqSeed,
		},
		KeySlotAlgorithms: map[string]string{
			"ops-wrap-pq": modulert.KeySlotAlgorithmX25519MLKEM768,
		},
	}
	bridge := modulert.NewHostBridge(nodeCtx, []string{"wallet_sign"})
	keyslotHandler := caps.NewKeyslotCapFactory()(nil, bridge)

	secretKey := []byte("0123456789abcdef0123456789abcdef")
	ctxLabel := "space-data-network/ops/session-1/v1"
	aad := []byte("session-1-epoch-1")
	hybridCT, ss, err := pqcrypto.Encapsulate(pqPub, nil)
	if err != nil {
		t.Fatalf("Encapsulate: %v", err)
	}
	aesKey, err := pqcrypto.DeriveAESKey(ss, ctxLabel)
	if err != nil {
		t.Fatalf("DeriveAESKey: %v", err)
	}
	nonce := make([]byte, pqcrypto.GCMNonceSize)
	_, _ = rand.Read(nonce)
	ctBody, tag, err := pqcrypto.GCMSeal(aesKey, nonce, aad, secretKey)
	if err != nil {
		t.Fatalf("GCMSeal: %v", err)
	}

	reqJSON, _ := json.Marshal(map[string]any{
		"slotId":        "ops-wrap-pq",
		"algorithm":     modulert.KeySlotAlgorithmX25519MLKEM768,
		"kemCiphertext": base64.StdEncoding.EncodeToString(hybridCT),
		"nonce":         base64.StdEncoding.EncodeToString(nonce),
		"ciphertext":    base64.StdEncoding.EncodeToString(ctBody),
		"tag":           base64.StdEncoding.EncodeToString(tag),
		"aad":           base64.StdEncoding.EncodeToString(aad),
		"context":       ctxLabel,
	})
	respRaw, err := keyslotHandler("keyslot.unwrap", reqJSON)
	if err != nil {
		t.Fatalf("keyslot.unwrap PQ error: %v", err)
	}
	var okResp struct {
		OK     bool `json:"ok"`
		Result struct {
			Plaintext string `json:"plaintext"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respRaw, &okResp); err != nil || !okResp.OK {
		t.Fatalf("keyslot.unwrap PQ failed: %s", string(respRaw))
	}
	gotPlain, err := base64.StdEncoding.DecodeString(okResp.Result.Plaintext)
	if err != nil || !bytes.Equal(gotPlain, secretKey) {
		t.Fatalf("keyslot.unwrap PQ plaintext mismatch: got %x want %x", gotPlain, secretKey)
	}

	// Classical X25519 request against a PQ slot must fail closed.
	classicalReq, _ := json.Marshal(map[string]any{
		"slotId":             "ops-wrap-pq",
		"ephemeralPublicKey": base64.StdEncoding.EncodeToString(hybridCT[:32]),
		"nonce":              base64.StdEncoding.EncodeToString(nonce),
		"ciphertext":         base64.StdEncoding.EncodeToString(append(ctBody, tag...)),
	})
	badRespRaw, _ := keyslotHandler("keyslot.unwrap", classicalReq)
	var errResp struct {
		OK bool `json:"ok"`
	}
	_ = json.Unmarshal(badRespRaw, &errResp)
	if errResp.OK {
		t.Fatalf("expected classical x25519 unwrap against PQ slot to fail closed, got %s", string(badRespRaw))
	}

	// 2. Secp256k1 (HD-derived SDN node) + Ed25519 SignGrant + FlatSQL $TNR/$TRE trust hydration.
	secpPriv, secpPub, err := libp2pcrypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateSecp256k1Key: %v", err)
	}
	secpPeer, err := peer.IDFromPublicKey(secpPub)
	if err != nil {
		t.Fatalf("peer.IDFromPublicKey(secp256k1): %v", err)
	}
	edPriv, edPub, err := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateEd25519Key: %v", err)
	}
	edPeer, err := peer.IDFromPublicKey(edPub)
	if err != nil {
		t.Fatalf("peer.IDFromPublicKey(ed25519): %v", err)
	}
	_, subjPub, err := libp2pcrypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateSecp256k1Key(subject): %v", err)
	}
	subjPeer, _ := peer.IDFromPublicKey(subjPub)

	secpGrant, err := peers.SignGrant(secpPriv, peers.Grant{
		Subject: edPeer,
		Level:   peers.Trusted,
	})
	if err != nil {
		t.Fatalf("SignGrant(secp256k1): %v", err)
	}
	if err := secpGrant.Verify(); err != nil {
		t.Fatalf("Verify(secp256k1): %v", err)
	}
	edGrant, err := peers.SignGrant(edPriv, peers.Grant{
		Subject: subjPeer,
		Level:   peers.Trusted,
	})
	if err != nil {
		t.Fatalf("SignGrant(ed25519): %v", err)
	}
	if err := edGrant.Verify(); err != nil {
		t.Fatalf("Verify(ed25519): %v", err)
	}

	tmpDir := t.TempDir()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("sds.NewValidator: %v", err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(tmpDir, "store"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Canonical SDS $TRE wire encoding for signed grants (secp256k1 + Ed25519).
	for _, g := range []peers.SignedGrant{secpGrant, edGrant} {
		treBytes, merr := g.MarshalBinary()
		if merr != nil {
			t.Fatalf("SignedGrant.MarshalBinary($TRE): %v", merr)
		}
		if !TRE.SizePrefixedTREBufferHasIdentifier(treBytes) {
			t.Fatalf("SignedGrant.MarshalBinary must emit canonical size-prefixed $TRE FlatBuffer")
		}
		if verr := validator.Validate(context.Background(), "TRE.fbs", treBytes); verr != nil {
			t.Fatalf("SignedGrant $TRE failed validator.Validate: %v", verr)
		}
		decoded, uerr := peers.UnmarshalSignedGrant(treBytes)
		if uerr != nil {
			t.Fatalf("UnmarshalSignedGrant($TRE): %v", uerr)
		}
		if verr := decoded.Verify(); verr != nil {
			t.Fatalf("decoded $TRE grant failed Verify: %v", verr)
		}
	}

	tStore, err := trust.NewStoreWithFlatSQL(store)
	if err != nil {
		t.Fatalf("NewStoreWithFlatSQL: %v", err)
	}
	if err := tStore.UpsertEdge(trust.Edge{
		Truster: secpPeer.String(),
		Trustee: edPeer.String(),
		Weight:  1.0,
	}); err != nil {
		t.Fatalf("UpsertEdge($TRE): %v", err)
	}
	loadedGraph, err := tStore.LoadGraph()
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	if edge, ok := loadedGraph.Edge(secpPeer.String(), edPeer.String()); !ok || edge.Weight != 1.0 {
		t.Fatalf("hydrated trust graph missing $TRE edge: ok=%v edge=%+v", ok, edge)
	}

	// 3. epm.Service.HandlePNMEPM CID fetch + mismatch rejection + verified PeerRegistry upsert.
	remoteReg := peers.NewRegistry(false, nil)
	masterSeed := make([]byte, pqcrypto.MasterSeedSize)
	_, _ = rand.Read(masterSeed)
	remotePQ, err := pqcrypto.DeriveIdentity(masterSeed, 0)
	if err != nil {
		t.Fatalf("DeriveIdentity: %v", err)
	}
	remoteIdentity := &wasm.DerivedIdentity{
		IdentityPubKey: secpPub,
		SigningPrivKey: edPriv,
		SigningPubKey:  edPub,
		EncryptionPub:  pqPub[:32],
	}
	remoteEPM := epm.NewService(remoteIdentity, remoteReg, edPeer, "", filepath.Join(tmpDir, "remote-epm"))
	if err := remoteEPM.SetPQIdentity(remotePQ); err != nil {
		t.Fatalf("remoteEPM.SetPQIdentity: %v", err)
	}
	if err := remoteEPM.Init(); err != nil {
		t.Fatalf("remoteEPM.Init: %v", err)
	}
	validEPMBytes := remoteEPM.GetNodeEPM()
	validEPMCID, err := epm.ComputeEPMCID(validEPMBytes)
	if err != nil {
		t.Fatalf("ComputeEPMCID: %v", err)
	}

	localReg := peers.NewRegistry(false, nil)
	localEPM := epm.NewService(nil, localReg, secpPeer, "", filepath.Join(tmpDir, "local-epm"))
	storedCh := make(chan peer.ID, 1)
	localEPM.SetOnPeerEPMStored(func(pid peer.ID, _ []byte) {
		storedCh <- pid
	})

	// Build a size-prefixed $PNM announcing validEPMCID.
	buildEPMPNM := func(cidStr string) []byte {
		b := flatbuffers.NewBuilder(256)
		cOff := b.CreateString(cidStr)
		fOff := b.CreateString("EPM")
		tOff := b.CreateString(time.Now().UTC().Format(time.RFC3339))
		PNM.PNMStart(b)
		PNM.PNMAddCID(b, cOff)
		PNM.PNMAddFILE_ID(b, fOff)
		PNM.PNMAddPUBLISH_TIMESTAMP(b, tOff)
		PNM.FinishSizePrefixedPNMBuffer(b, PNM.PNMEnd(b))
		return append([]byte(nil), b.FinishedBytes()...)
	}

	// Tampered block bytes must be rejected by CID check.
	localEPM.SetCIDFetcher(func(_ context.Context, _ string) ([]byte, error) {
		return []byte("tampered-epm-bytes"), nil
	})
	localEPM.HandlePNMEPM(buildEPMPNM(validEPMCID), edPeer.String())
	if _, err := localReg.GetPeer(edPeer); err == nil {
		t.Fatalf("expected tampered EPM CID mismatch to be rejected")
	}

	// Valid block bytes must verify and upsert into PeerRegistry.
	localEPM.SetCIDFetcher(func(_ context.Context, cidStr string) ([]byte, error) {
		if cidStr != validEPMCID {
			return nil, context.DeadlineExceeded
		}
		return validEPMBytes, nil
	})
	localEPM.HandlePNMEPM(buildEPMPNM(validEPMCID), edPeer.String())
	select {
	case gotPID := <-storedCh:
		if gotPID != edPeer {
			t.Fatalf("HandlePNMEPM stored wrong peer: got %s want %s", gotPID, edPeer)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("HandlePNMEPM did not store verified EPM")
	}

	// 4. channelkeys PQ X25519_MLKEM768 + KeyCommitment + RemoveMember forward secrecy + DeriveInviteKey.
	aliceSeed, alicePub, _ := pqcrypto.GenerateHybrid()
	bobSeed, bobPub, _ := pqcrypto.GenerateHybrid()
	ch, err := channelkeys.New("ops-room-42")
	if err != nil {
		t.Fatalf("channelkeys.New: %v", err)
	}
	_ = ch.AddMember(channelkeys.Member{ID: "alice", PublicKey: alicePub, KeyExchange: ecies.X25519MLKEM768})
	_ = ch.AddMember(channelkeys.Member{ID: "bob", PublicKey: bobPub, KeyExchange: ecies.X25519MLKEM768})
	commitCtx := ch.CommittedContext()
	envs, err := ch.WrapForMembersWithCommitment()
	if err != nil {
		t.Fatalf("WrapForMembersWithCommitment: %v", err)
	}
	if len(envs) != 2 || len(ch.KeyCommitment()) != 32 {
		t.Fatalf("unexpected wrapped envelopes=%d commitment=%d", len(envs), len(ch.KeyCommitment()))
	}
	aliceKey, err := channelkeys.UnwrapForMember(aliceSeed, envs[0].ENC, envs[0].KMF, commitCtx)
	if err != nil || !bytes.Equal(aliceKey, ch.ContentKey()) {
		t.Fatalf("alice PQ unwrap failed: %v", err)
	}
	if _, err := channelkeys.UnwrapForMember(bobSeed, envs[1].ENC, envs[1].KMF, commitCtx+"-tampered"); err == nil {
		t.Fatalf("expected split-key wrong commitment context to fail unwrap")
	}
	if err := ch.RemoveMember("bob"); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	envs2, err := ch.WrapForMembersWithCommitment()
	if err != nil || len(envs2) != 1 || envs2[0].Epoch != 2 {
		t.Fatalf("post-removal rekey failed: envs=%d err=%v", len(envs2), err)
	}
	if _, err := channelkeys.UnwrapForMember(bobSeed, envs2[0].ENC, envs2[0].KMF, ch.CommittedContext()); err == nil {
		t.Fatalf("removed member bob must not unwrap epoch-2 key")
	}
	invKey, err := channelkeys.DeriveInviteKey("ops-room-42", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil || len(invKey) != 32 {
		t.Fatalf("DeriveInviteKey failed: %v", err)
	}
	opsTopic, err := channelkeys.OpsTopic("session-1", "clock")
	if err != nil || opsTopic != "/spacedatanetwork/ops/session-1/clock" {
		t.Fatalf("OpsTopic unexpected: %q %v", opsTopic, err)
	}

	// 5. /ws <-> HTTP publish fan-out + safe operational topic subscriptions.
	wsHandler := api.NewWSHandler(nil, validator)
	pubCfg := &config.PublishingConfig{
		Enabled:        true,
		AllowedSchemas: []string{"COT.fbs"},
	}
	quotas := api.NewStorageQuotaManager(store, 16<<20)
	pubHandler := api.NewPublishHandler(store, validator, quotas, pubCfg, nil)
	pubHandler.SetOnPublished(wsHandler.BroadcastSchema)

	mux := http.NewServeMux()
	mux.Handle("/ws", wsHandler)
	pubHandler.RegisterUnauthenticatedRoutes(mux, secpPeer.String())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	sendDSS := func(target string, action int8) {
		b := flatbuffers.NewBuilder(128)
		sOff := b.CreateString(target)
		DSS.DSSStart(b)
		DSS.DSSAddSCHEMA_NAME(b, sOff)
		DSS.DSSAddREQUESTED_ACTION(b, DSS.EnumValuesdssAction["Subscribe"])
		DSS.FinishSizePrefixedDSSBuffer(b, DSS.DSSEnd(b))
		if err := conn.WriteMessage(websocket.BinaryMessage, b.FinishedBytes()); err != nil {
			t.Fatalf("ws write DSS(%s): %v", target, err)
		}
		_, ackRaw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read DSS ack(%s): %v", target, err)
		}
		if !DSS.SizePrefixedDSSBufferHasIdentifier(ackRaw) {
			t.Fatalf("expected $DSS ack for %s, got non-DSS frame (%d bytes)", target, len(ackRaw))
		}
	}

	sendDSS("COT.fbs", 2)
	sendDSS(opsTopic, 2)

	// Publish a $COT over HTTP and verify immediate /ws binary delivery.
	cb := flatbuffers.NewBuilder(256)
	uidOff := cb.CreateString("field-operator-alpha")
	typeOff := cb.CreateString("a-f-G-U-C")
	COT.COTStart(cb)
	COT.COTAddUID(cb, uidOff)
	COT.COTAddTYPE(cb, typeOff)
	COT.FinishSizePrefixedCOTBuffer(cb, COT.COTEnd(cb))
	cotFrame := append([]byte(nil), cb.FinishedBytes()...)

	resp, err := http.Post(srv.URL+"/api/v1/data/publish/COT.fbs", "application/octet-stream", bytes.NewReader(cotFrame))
	if err != nil {
		t.Fatalf("POST /api/v1/data/publish/COT.fbs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST COT status=%d want 201", resp.StatusCode)
	}

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, gotWSFrame, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ws did not receive HTTP-published COT frame: %v", err)
	}
	if !bytes.Equal(gotWSFrame, cotFrame) {
		t.Fatalf("ws received altered COT frame: got %d bytes want %d bytes", len(gotWSFrame), len(cotFrame))
	}

	// BroadcastTopic fans out directly to opsTopic subscribers.
	wsHandler.BroadcastTopic(opsTopic, cotFrame)
	_, gotTopicFrame, err := conn.ReadMessage()
	if err != nil || !bytes.Equal(gotTopicFrame, cotFrame) {
		t.Fatalf("BroadcastTopic(%s) failed: err=%v len=%d", opsTopic, err, len(gotTopicFrame))
	}

	// 6. Open-lane require_valid_signature_schemas (ML-DSA-65 + Ed25519),
	// per-key rate limiting, and GET /api/v1/data/records/{schema}/{cid} expose headers.
	authDB := filepath.Join(t.TempDir(), "auth.db")
	userStore, err := auth.NewUserStore(authDB, nil)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	t.Cleanup(func() { _ = userStore.Close() })
	sessionStore, err := auth.NewSessionStore(userStore.DB())
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	authHandler := auth.NewHandler(userStore, sessionStore, time.Hour, "", "")
	signedOpenCfg := &config.PublishingConfig{
		Enabled:                      true,
		AllowedSchemas:               []string{"COT.fbs"},
		OpenSchemas:                  []string{"COT.fbs"},
		RequireValidSignatureSchemas: []string{"COT.fbs"},
		OpenPublishesPerMinute:       10,
		OpenPublishesPerMinutePerKey: 1,
	}
	signedPub := api.NewPublishHandler(store, validator, quotas, signedOpenCfg, authHandler)
	dataQuery := api.NewDataQueryHandler(store)
	openMux := http.NewServeMux()
	signedPub.RegisterRoutes(openMux)
	dataQuery.RegisterRoutes(openMux)
	openSrv := httptest.NewServer(openMux)
	t.Cleanup(openSrv.Close)

	// 6a. Unsigned open publish must fail with 401.
	unsignedResp, err := http.Post(openSrv.URL+"/api/v1/data/publish/COT.fbs", "application/octet-stream", bytes.NewReader(cotFrame))
	if err != nil {
		t.Fatalf("unsigned POST: %v", err)
	}
	unsignedResp.Body.Close()
	if unsignedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned open publish status=%d want 401", unsignedResp.StatusCode)
	}

	// 6b. ML-DSA-65 self-signed open publish succeeds (201) and returns CID.
	pqSignSeed := make([]byte, pqcrypto.MLDSASeedSize)
	_, _ = rand.Read(pqSignSeed)
	pqSignPub, err := pqcrypto.MLDSA65PublicKey(pqSignSeed)
	if err != nil {
		t.Fatalf("MLDSA65PublicKey: %v", err)
	}
	openPath := "/api/v1/data/publish/COT.fbs"
	canonMsg := api.OpenPublishCanonicalMessage(http.MethodPost, openPath, cotFrame)
	pqSig, err := pqcrypto.MLDSA65Sign(pqSignSeed, canonMsg)
	if err != nil {
		t.Fatalf("MLDSA65Sign: %v", err)
	}
	pqReq, _ := http.NewRequest(http.MethodPost, openSrv.URL+openPath, bytes.NewReader(cotFrame))
	pqReq.Header.Set("Authorization", fmt.Sprintf(`%s pubkey="%s", algorithm="ml-dsa-65", signature="%s"`,
		api.OpenPublishSignedScheme, hex.EncodeToString(pqSignPub), hex.EncodeToString(pqSig)))
	pqResp, err := http.DefaultClient.Do(pqReq)
	if err != nil {
		t.Fatalf("ML-DSA signed POST: %v", err)
	}
	var pqOut map[string]interface{}
	_ = json.NewDecoder(pqResp.Body).Decode(&pqOut)
	pqResp.Body.Close()
	if pqResp.StatusCode != http.StatusCreated {
		t.Fatalf("ML-DSA signed open publish status=%d want 201 (%v)", pqResp.StatusCode, pqOut)
	}
	publishedCID, _ := pqOut["cid"].(string)
	if publishedCID == "" {
		t.Fatalf("missing cid in signed open publish response: %v", pqOut)
	}

	// 6c. Second immediate request from same ML-DSA key hits per-key rate limit (429).
	pqReq2, _ := http.NewRequest(http.MethodPost, openSrv.URL+openPath, bytes.NewReader(cotFrame))
	pqReq2.Header.Set("Authorization", pqReq.Header.Get("Authorization"))
	pqResp2, err := http.DefaultClient.Do(pqReq2)
	if err != nil {
		t.Fatalf("second ML-DSA POST: %v", err)
	}
	pqResp2.Body.Close()
	if pqResp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("per-key rate limit status=%d want 429", pqResp2.StatusCode)
	}

	// 6d. Independent Ed25519 key is NOT blocked by the first key's per-key rate bucket.
	edOpenPub, edOpenPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	edSig := ed25519.Sign(edOpenPriv, canonMsg)
	edReq, _ := http.NewRequest(http.MethodPost, openSrv.URL+openPath, bytes.NewReader(cotFrame))
	edReq.Header.Set("Authorization", fmt.Sprintf(`%s pubkey="%s", algorithm="ed25519", signature="%s"`,
		api.OpenPublishSignedScheme, hex.EncodeToString(edOpenPub), hex.EncodeToString(edSig)))
	edResp, err := http.DefaultClient.Do(edReq)
	if err != nil {
		t.Fatalf("Ed25519 signed POST: %v", err)
	}
	edResp.Body.Close()
	if edResp.StatusCode != http.StatusCreated {
		t.Fatalf("Ed25519 signed open publish status=%d want 201", edResp.StatusCode)
	}

	// 6e. Tampered signature must fail with 401.
	badSig := append([]byte(nil), edSig...)
	badSig[0] ^= 0xff
	badReq, _ := http.NewRequest(http.MethodPost, openSrv.URL+openPath, bytes.NewReader(cotFrame))
	badReq.Header.Set("Authorization", fmt.Sprintf(`%s pubkey="%s", algorithm="ed25519", signature="%s"`,
		api.OpenPublishSignedScheme, hex.EncodeToString(edOpenPub), hex.EncodeToString(badSig)))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("tampered POST: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered open publish status=%d want 401", badResp.StatusCode)
	}

	// 6f. GET /api/v1/data/records/COT.fbs/{cid} exposes X-SDN-* headers for browser clients.
	getResp, err := http.Get(openSrv.URL + "/api/v1/data/records/COT.fbs/" + publishedCID)
	if err != nil {
		t.Fatalf("GET record by CID: %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET record status=%d want 200", getResp.StatusCode)
	}
	if !strings.Contains(getResp.Header.Get("Access-Control-Expose-Headers"), "X-SDN-Record-ID") {
		t.Fatalf("missing X-SDN-Record-ID in Access-Control-Expose-Headers: %q", getResp.Header.Get("Access-Control-Expose-Headers"))
	}

	// 7. Flow-bundle (mod == nil) binary-safe pubsub.subscribe + pubsub.publish
	// over real libp2p GossipSub without UTF-8 replacement corruption.
	psCtx, psCancel := context.WithCancel(context.Background())
	t.Cleanup(psCancel)
	h1, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatalf("libp2p.New h1: %v", err)
	}
	t.Cleanup(func() { _ = h1.Close() })
	h2, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatalf("libp2p.New h2: %v", err)
	}
	t.Cleanup(func() { _ = h2.Close() })
	if err := h2.Connect(psCtx, peer.AddrInfo{ID: h1.ID(), Addrs: h1.Addrs()}); err != nil {
		t.Fatalf("h2.Connect(h1): %v", err)
	}
	ps1, err := pubsub.NewGossipSub(psCtx, h1)
	if err != nil {
		t.Fatalf("NewGossipSub ps1: %v", err)
	}
	ps2, err := pubsub.NewGossipSub(psCtx, h2)
	if err != nil {
		t.Fatalf("NewGossipSub ps2: %v", err)
	}
	flowBridge := modulert.NewHostBridge(nodeCtx, []string{"pubsub"})
	t.Cleanup(flowBridge.CancelPubSub)
	receivedCh := make(chan []byte, 4)
	flowBridge.SetPubSubSink(func(_ context.Context, topic, from string, data, _ []byte) {
		if topic == opsTopic {
			receivedCh <- append([]byte(nil), data...)
		}
	})
	psHandler1 := caps.NewPubSubBridgeCapFactory(ps1)(nil, flowBridge)
	psHandler2 := caps.NewPubSubBridgeCapFactory(ps2)(nil, modulert.NewHostBridge(nodeCtx, []string{"pubsub"}))
	subPayload, _ := json.Marshal(map[string]string{"topic": opsTopic})
	subResp, err := psHandler1("pubsub.subscribe", subPayload)
	if err != nil || !strings.Contains(string(subResp), `"subscribed"`) {
		t.Fatalf("flow pubsub.subscribe failed: err=%v resp=%s", err, string(subResp))
	}
	// Publish non-UTF-8 binary bytes (0xff 0xfe 0x00 0x80 + cotFrame) until mesh forms.
	binaryFrame := append([]byte{0xff, 0xfe, 0x00, 0x80}, cotFrame...)
	pubPayload, _ := json.Marshal(map[string]string{
		"topic":  opsTopic,
		"base64": base64.StdEncoding.EncodeToString(binaryFrame),
	})
	var gotBinary []byte
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && gotBinary == nil {
		_, _ = psHandler2("pubsub.publish", pubPayload)
		select {
		case gotBinary = <-receivedCh:
		case <-time.After(150 * time.Millisecond):
		}
	}
	if !bytes.Equal(gotBinary, binaryFrame) {
		t.Fatalf("flow binary pubsub frame mismatch: got %d bytes want %d bytes", len(gotBinary), len(binaryFrame))
	}

	// 8. SDS v1.360.0 ($ADJ, $DVA, $OPS, $ORD, $WRS) FlatSQL storage + validation
	// and $DVA hardware-attestation Trust Tier 5 vs software Tier <= 4 cap + revocation.
	buildSignedDVA := func(
		rootSeed, rootPub, devSeed, devPub, devEncPub []byte,
		deviceID, platformName, fmtName string,
		requestedTier byte,
		revSeq uint32,
		revoked bool,
		attBlob, hwP256, nonce []byte,
	) []byte {
		notBeforeMs := uint64(time.Now().Add(-time.Hour).UnixMilli())
		notAfterMs := uint64(time.Now().Add(24 * time.Hour).UnixMilli())
		revokedAtMs := uint64(time.Now().UnixMilli())
		build := func(rootSig, devSig []byte) []byte {
			b := flatbuffers.NewBuilder(8192)
			delID := b.CreateString("delegation-" + deviceID)
			rootHex := b.CreateString(hex.EncodeToString(rootPub))
			epmCID := b.CreateString("bafk-root-epm")
			devIDOff := b.CreateString(deviceID)
			devLbl := b.CreateString("Field Phone " + deviceID)
			signAlg := b.CreateString("ml-dsa-65")
			encAlg := b.CreateString("x25519-ml-kem-768")
			rootAlg := b.CreateString("ml-dsa-65")
			var revReason flatbuffers.UOffsetT
			if revoked {
				revReason = b.CreateString("DEVICE_LOST")
			}
			devSignOff := b.CreateByteVector(devPub)
			devEncOff := b.CreateByteVector(devEncPub)
			var hwOff, blobOff, nonceOff, rootSigOff, devSigOff flatbuffers.UOffsetT
			if len(hwP256) > 0 {
				hwOff = b.CreateByteVector(hwP256)
			}
			if len(attBlob) > 0 {
				blobOff = b.CreateByteVector(attBlob)
			}
			if len(nonce) > 0 {
				nonceOff = b.CreateByteVector(nonce)
			}
			if len(rootSig) > 0 {
				rootSigOff = b.CreateByteVector(rootSig)
			}
			if len(devSig) > 0 {
				devSigOff = b.CreateByteVector(devSig)
			}
			DVA.DVAStart(b)
			DVA.DVAAddDELEGATION_ID(b, delID)
			DVA.DVAAddROOT_PUBKEY(b, rootHex)
			DVA.DVAAddROOT_EPM_CID(b, epmCID)
			DVA.DVAAddDEVICE_ID(b, devIDOff)
			DVA.DVAAddDEVICE_LABEL(b, devLbl)
			DVA.DVAAddPLATFORM(b, DVA.EnumValuesdvaPlatform[platformName])
			DVA.DVAAddATTESTATION_FORMAT(b, DVA.EnumValuesdvaAttestationFormat[fmtName])
			DVA.DVAAddSIGNING_ALGORITHM(b, signAlg)
			DVA.DVAAddENCRYPTION_ALGORITHM(b, encAlg)
			DVA.DVAAddROOT_SIGNATURE_ALGORITHM(b, rootAlg)
			DVA.DVAAddMAX_TRUST_TIER(b, requestedTier)
			DVA.DVAAddNOT_BEFORE_MS(b, notBeforeMs)
			DVA.DVAAddNOT_AFTER_MS(b, notAfterMs)
			DVA.DVAAddREVISION_SEQ(b, revSeq)
			DVA.DVAAddREVOKED(b, revoked)
			if revoked {
				DVA.DVAAddREVOKED_AT_MS(b, revokedAtMs)
				DVA.DVAAddREVOCATION_REASON(b, revReason)
			}
			DVA.DVAAddDELEGATED_SIGNING_PUBKEY(b, devSignOff)
			DVA.DVAAddDELEGATED_ENCRYPTION_PUBKEY(b, devEncOff)
			if hwOff != 0 {
				DVA.DVAAddHARDWARE_P256_PUBKEY(b, hwOff)
			}
			if blobOff != 0 {
				DVA.DVAAddATTESTATION_BLOB(b, blobOff)
			}
			if nonceOff != 0 {
				DVA.DVAAddATTESTATION_NONCE(b, nonceOff)
			}
			if rootSigOff != 0 {
				DVA.DVAAddROOT_SIGNATURE(b, rootSigOff)
			}
			if devSigOff != 0 {
				DVA.DVAAddDEVICE_COUNTERSIGNATURE(b, devSigOff)
			}
			DVA.FinishSizePrefixedDVABuffer(b, DVA.DVAEnd(b))
			return append([]byte(nil), b.FinishedBytes()...)
		}
		unsigned := build(nil, nil)
		payload := peers.DVASigningPayload(DVA.GetSizePrefixedRootAsDVA(unsigned, 0))
		rootSig, sErr := pqcrypto.MLDSA65Sign(rootSeed, payload)
		if sErr != nil {
			t.Fatalf("MLDSA65Sign root DVA: %v", sErr)
		}
		var devSig []byte
		if !revoked {
			devSig, sErr = pqcrypto.MLDSA65Sign(devSeed, payload)
			if sErr != nil {
				t.Fatalf("MLDSA65Sign device DVA: %v", sErr)
			}
		}
		return build(rootSig, devSig)
	}

	devSignSeed := make([]byte, pqcrypto.MLDSASeedSize)
	_, _ = rand.Read(devSignSeed)
	devSignPub, _ := pqcrypto.MLDSA65PublicKey(devSignSeed)
	_, devEncPub, _ := pqcrypto.GenerateHybrid()
	attNonce := make([]byte, 32)
	_, _ = rand.Read(attNonce)
	hwP256 := make([]byte, 65)
	hwP256[0] = 0x04
	attBlob := []byte("apple-app-attest-cbor-evidence")

	hwDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-hw-1", "APPLE_SECURE_ENCLAVE", "APPLE_APP_ATTEST_CBOR", 5, 1, false, attBlob, hwP256, attNonce)
	swDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-sw-1", "SOFTWARE", "NONE", 5, 1, false, nil, nil, nil)
	revokedHWDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-hw-1", "APPLE_SECURE_ENCLAVE", "APPLE_APP_ATTEST_CBOR", 5, 2, true, attBlob, hwP256, attNonce)

	// Verify FlatSQL storage & validation of all 5 new SDS v1.360.0 standards.
	bOPS := flatbuffers.NewBuilder(256)
	opsID := bOPS.CreateString("ops-session-1")
	opsTitle := bOPS.CreateString("Orbital Wargame Alpha")
	opsScn := bOPS.CreateString("bafk-scn-1")
	opsRoom := bOPS.CreateString("room-alpha")
	opsSigner := bOPS.CreateString(hex.EncodeToString(pqSignPub[:16]))
	OPS.OPSStart(bOPS)
	OPS.OPSAddSESSION_ID(bOPS, opsID)
	OPS.OPSAddTITLE(bOPS, opsTitle)
	OPS.OPSAddSCENARIO_CID(bOPS, opsScn)
	OPS.OPSAddROOT_ROOM_ID(bOPS, opsRoom)
	OPS.OPSAddSIGNER_PUBKEY(bOPS, opsSigner)
	OPS.FinishSizePrefixedOPSBuffer(bOPS, OPS.OPSEnd(bOPS))

	bORD := flatbuffers.NewBuilder(256)
	ordID := bORD.CreateString("ord-1")
	ordSess := bORD.CreateString("ops-session-1")
	ordRoom := bORD.CreateString("room-alpha")
	ordIssuer := bORD.CreateString(hex.EncodeToString(pqSignPub[:16]))
	ORD.ORDStart(bORD)
	ORD.ORDAddORDER_ID(bORD, ordID)
	ORD.ORDAddSESSION_ID(bORD, ordSess)
	ORD.ORDAddROOM_ID(bORD, ordRoom)
	ORD.ORDAddISSUER_PUBKEY(bORD, ordIssuer)
	ORD.FinishSizePrefixedORDBuffer(bORD, ORD.ORDEnd(bORD))

	bADJ := flatbuffers.NewBuilder(256)
	adjID := bADJ.CreateString("adj-1")
	adjSess := bADJ.CreateString("ops-session-1")
	adjMod := bADJ.CreateString("analysis/sdn-wargame-referee")
	adjWasm := bADJ.CreateString("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	adjHash := bADJ.CreateByteVector(make([]byte, 32))
	ADJ.ADJStart(bADJ)
	ADJ.ADJAddADJUDICATION_ID(bADJ, adjID)
	ADJ.ADJAddSESSION_ID(bADJ, adjSess)
	ADJ.ADJAddENGINE_MODULE_ID(bADJ, adjMod)
	ADJ.ADJAddENGINE_WASM_SHA256(bADJ, adjWasm)
	ADJ.ADJAddSTATE_HASH_SHA256(bADJ, adjHash)
	ADJ.FinishSizePrefixedADJBuffer(bADJ, ADJ.ADJEnd(bADJ))

	bWRS := flatbuffers.NewBuilder(256)
	wrsID := bWRS.CreateString("wrs-1")
	wrsRoom := bWRS.CreateString("room-alpha")
	wrsFrom := bWRS.CreateString(hex.EncodeToString(pqSignPub[:16]))
	WRS.WRSStart(bWRS)
	WRS.WRSAddSIGNAL_ID(bWRS, wrsID)
	WRS.WRSAddROOM_ID(bWRS, wrsRoom)
	WRS.WRSAddFROM_PUBKEY(bWRS, wrsFrom)
	WRS.FinishSizePrefixedWRSBuffer(bWRS, WRS.WRSEnd(bWRS))

	for _, tc := range []struct {
		schema string
		bytes  []byte
	}{
		{"DVA.fbs", hwDVA},
		{"OPS.fbs", append([]byte(nil), bOPS.FinishedBytes()...)},
		{"ORD.fbs", append([]byte(nil), bORD.FinishedBytes()...)},
		{"ADJ.fbs", append([]byte(nil), bADJ.FinishedBytes()...)},
		{"WRS.fbs", append([]byte(nil), bWRS.FinishedBytes()...)},
	} {
		if verr := validator.Validate(context.Background(), tc.schema, tc.bytes); verr != nil {
			t.Fatalf("validator.Validate(%s): %v", tc.schema, verr)
		}
		cid, serr := store.Store(tc.schema, tc.bytes, secpPeer.String(), nil)
		if serr != nil || cid == "" {
			t.Fatalf("FlatSQLStore.Store(%s): cid=%q err=%v", tc.schema, cid, serr)
		}
	}

	// Verify hardware-attested Tier 5 vs software Tier <= 4 cap + instant revocation.
	reg := peers.NewRegistry(false, nil)
	_ = reg.AddPeer(&peers.TrustedPeer{ID: secpPeer, TrustLevel: peers.Ultimate})
	_ = reg.AddPeer(&peers.TrustedPeer{ID: edPeer, TrustLevel: peers.Ultimate})

	now := time.Now().UTC()
	hwAtt, err := reg.ApplyDeviceAttestation(secpPeer, hwDVA, now)
	if err != nil || !hwAtt.HardwareAttested || hwAtt.EffectiveMaxTier != peers.Ultimate {
		t.Fatalf("hardware $DVA must unlock Tier 5 (Ultimate): att=%+v err=%v", hwAtt, err)
	}
	if got := reg.EffectiveTrustLevel(secpPeer); got != peers.Ultimate {
		t.Fatalf("hardware-attested peer EffectiveTrustLevel=%v want Ultimate(5)", got)
	}

	swAtt, err := reg.ApplyDeviceAttestation(edPeer, swDVA, now)
	if err != nil || swAtt.HardwareAttested || swAtt.EffectiveMaxTier != peers.Admin {
		t.Fatalf("software $DVA must cap at Tier 4 (Admin): att=%+v err=%v", swAtt, err)
	}
	if got := reg.EffectiveTrustLevel(edPeer); got != peers.Admin {
		t.Fatalf("software peer EffectiveTrustLevel=%v want Admin(4)", got)
	}

	if _, err := reg.ApplyDeviceAttestation(secpPeer, revokedHWDVA, now); err != nil {
		t.Fatalf("ApplyDeviceAttestation(revoked): %v", err)
	}
	if got := reg.EffectiveTrustLevel(secpPeer); got != peers.Never {
		t.Fatalf("revoked device EffectiveTrustLevel=%v want Never(-1)", got)
	}
	if _, err := reg.ApplyDeviceAttestation(secpPeer, hwDVA, now); err == nil {
		t.Fatalf("expected stale pre-revocation $DVA revision to be rejected")
	}
}
