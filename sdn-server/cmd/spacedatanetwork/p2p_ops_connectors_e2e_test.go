package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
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
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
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
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/channelkeys"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/ecies"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/protocol"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/storefront"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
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

	// Build a size-prefixed $PNM announcing validEPMCID (optionally signed).
	buildEPMPNM := func(cidStr string, sign bool) []byte {
		b := flatbuffers.NewBuilder(512)
		cOff := b.CreateString(cidStr)
		fOff := b.CreateString("EPM")
		tOff := b.CreateString(time.Now().UTC().Format(time.RFC3339))
		aOff := b.CreateString("/p2p/" + edPeer.String())
		var sigOff, sigTypeOff flatbuffers.UOffsetT
		if sign {
			sigBytes, sErr := edPriv.Sign([]byte(cidStr))
			if sErr != nil {
				t.Fatalf("edPriv.Sign PNM: %v", sErr)
			}
			sigOff = b.CreateString(hex.EncodeToString(sigBytes))
			sigTypeOff = b.CreateString(sds.SignatureTypeEd25519)
		}
		PNM.PNMStart(b)
		PNM.PNMAddCID(b, cOff)
		PNM.PNMAddFILE_ID(b, fOff)
		PNM.PNMAddPUBLISH_TIMESTAMP(b, tOff)
		PNM.PNMAddMULTIFORMAT_ADDRESS(b, aOff)
		if sigOff != 0 {
			PNM.PNMAddSIGNATURE(b, sigOff)
			PNM.PNMAddSIGNATURE_TYPE(b, sigTypeOff)
		}
		PNM.FinishSizePrefixedPNMBuffer(b, PNM.PNMEnd(b))
		return append([]byte(nil), b.FinishedBytes()...)
	}

	// Unsigned EPM PNM must be rejected before fetching (#3370).
	localEPM.SetCIDFetcher(func(_ context.Context, cidStr string) ([]byte, error) {
		if cidStr == validEPMCID {
			return validEPMBytes, nil
		}
		return nil, context.DeadlineExceeded
	})
	localEPM.HandlePNMEPM(buildEPMPNM(validEPMCID, false), edPeer.String())
	if _, err := localReg.GetPeer(edPeer); err == nil {
		t.Fatalf("expected unsigned EPM PNM to be rejected")
	}

	// Tampered block bytes must be rejected by CID check.
	localEPM.SetCIDFetcher(func(_ context.Context, _ string) ([]byte, error) {
		return []byte("tampered-epm-bytes"), nil
	})
	localEPM.HandlePNMEPM(buildEPMPNM(validEPMCID, true), edPeer.String())
	if _, err := localReg.GetPeer(edPeer); err == nil {
		t.Fatalf("expected tampered EPM CID mismatch to be rejected")
	}

	// Valid signed PNM + matching block bytes must verify and upsert into PeerRegistry.
	localEPM.SetCIDFetcher(func(_ context.Context, cidStr string) ([]byte, error) {
		if cidStr != validEPMCID {
			return nil, context.DeadlineExceeded
		}
		return validEPMBytes, nil
	})
	localEPM.HandlePNMEPM(buildEPMPNM(validEPMCID, true), edPeer.String())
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

	// Verify Phase 0 (#3370 / T-07):
	//  - Dummy unverified attestation blob fails closed to Tier 4 (Admin);
	//  - Real cryptographic Apple App Attest CBOR + Android StrongBox X.509 cert
	//    chains pinned to trusted roots unlock Tier 5 (Ultimate);
	//  - Revocation drops to Never (-1), and both stale rev 1 AND equal-seq
	//    non-revoked rev 2 are rejected.
	reg := peers.NewRegistry(false, nil)
	_ = reg.AddPeer(&peers.TrustedPeer{ID: secpPeer, TrustLevel: peers.Ultimate})
	_ = reg.AddPeer(&peers.TrustedPeer{ID: edPeer, TrustLevel: peers.Ultimate})
	_ = reg.AddPeer(&peers.TrustedPeer{ID: subjPeer, TrustLevel: peers.Ultimate})

	now := time.Now().UTC()

	// 8a. Dummy raw blob MUST fail closed to Tier 4.
	dummyAtt, err := peers.VerifyDVA(hwDVA, now)
	if err != nil || dummyAtt.HardwareAttested || dummyAtt.EffectiveMaxTier != peers.Admin {
		t.Fatalf("dummy raw attestation blob must fail closed to Tier 4 (Admin): att=%+v err=%v", dummyAtt, err)
	}

	// 8b. Build real cryptographic Apple App Attest CBOR + Android StrongBox X.509 chains.
	appleRoots, appleLeafP256, appleCBOR := buildTestAppleAppAttest(t, attNonce, now)
	androidRoots, androidLeafP256, androidX509 := buildTestAndroidStrongBoxAttest(t, attNonce, now)
	dvaOpts := peers.DVAVerifyOptions{
		TrustedAppleRoots:   appleRoots,
		TrustedAndroidRoots: androidRoots,
	}

	realAppleDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-apple-real-1", "APPLE_SECURE_ENCLAVE", "APPLE_APP_ATTEST_CBOR", 5, 1, false, appleCBOR, appleLeafP256, attNonce)
	realAndroidDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-android-real-1", "ANDROID_STRONGBOX", "ANDROID_KEY_ATTEST_X509", 5, 1, false, androidX509, androidLeafP256, attNonce)
	revokedRealAppleDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-apple-real-1", "APPLE_SECURE_ENCLAVE", "APPLE_APP_ATTEST_CBOR", 5, 2, true, appleCBOR, appleLeafP256, attNonce)
	equalSeqUnrevokeDVA := buildSignedDVA(pqSignSeed, pqSignPub, devSignSeed, devSignPub, devEncPub,
		"dev-apple-real-1", "APPLE_SECURE_ENCLAVE", "APPLE_APP_ATTEST_CBOR", 5, 2, false, appleCBOR, appleLeafP256, attNonce)

	hwAtt, err := reg.ApplyDeviceAttestationWithOptions(secpPeer, realAppleDVA, now, dvaOpts)
	if err != nil || !hwAtt.HardwareAttested || hwAtt.EffectiveMaxTier != peers.Ultimate {
		t.Fatalf("verified Apple App Attest $DVA must unlock Tier 5 (Ultimate): att=%+v err=%v", hwAtt, err)
	}
	if got := reg.EffectiveTrustLevel(secpPeer); got != peers.Ultimate {
		t.Fatalf("hardware-attested Apple peer EffectiveTrustLevel=%v want Ultimate(5)", got)
	}

	sbAtt, err := reg.ApplyDeviceAttestationWithOptions(subjPeer, realAndroidDVA, now, dvaOpts)
	if err != nil || !sbAtt.HardwareAttested || sbAtt.EffectiveMaxTier != peers.Ultimate {
		t.Fatalf("verified Android StrongBox $DVA must unlock Tier 5 (Ultimate): att=%+v err=%v", sbAtt, err)
	}

	swAtt, err := reg.ApplyDeviceAttestationWithOptions(edPeer, swDVA, now, dvaOpts)
	if err != nil || swAtt.HardwareAttested || swAtt.EffectiveMaxTier != peers.Admin {
		t.Fatalf("software $DVA must cap at Tier 4 (Admin): att=%+v err=%v", swAtt, err)
	}
	if got := reg.EffectiveTrustLevel(edPeer); got != peers.Admin {
		t.Fatalf("software peer EffectiveTrustLevel=%v want Admin(4)", got)
	}

	if _, err := reg.ApplyDeviceAttestationWithOptions(secpPeer, revokedRealAppleDVA, now, dvaOpts); err != nil {
		t.Fatalf("ApplyDeviceAttestation(revoked): %v", err)
	}
	if got := reg.EffectiveTrustLevel(secpPeer); got != peers.Never {
		t.Fatalf("revoked device EffectiveTrustLevel=%v want Never(-1)", got)
	}
	if _, err := reg.ApplyDeviceAttestationWithOptions(secpPeer, realAppleDVA, now, dvaOpts); err == nil {
		t.Fatalf("expected stale pre-revocation $DVA revision to be rejected")
	}
	if _, err := reg.ApplyDeviceAttestationWithOptions(secpPeer, equalSeqUnrevokeDVA, now, dvaOpts); err == nil {
		t.Fatalf("expected equal-seq non-revoked $DVA to be rejected after revocation")
	}
	_ = revokedHWDVA
}

func cborWriteHead(buf *bytes.Buffer, major byte, n uint64) {
	prefix := major << 5
	switch {
	case n < 24:
		buf.WriteByte(prefix | byte(n))
	case n <= 0xff:
		buf.WriteByte(prefix | 24)
		buf.WriteByte(byte(n))
	case n <= 0xffff:
		buf.WriteByte(prefix | 25)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	default:
		buf.WriteByte(prefix | 26)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	}
}

func buildTestAppleAppAttest(t *testing.T, nonce []byte, now time.Time) (*x509.CertPool, []byte, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate apple root key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Apple App Attest Root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create apple root cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse apple root cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate apple leaf key: %v", err)
	}
	authData := make([]byte, 37)
	authData[32] = 0x41
	clientHash := sha256.Sum256(nonce)
	expectedNonce := sha256.Sum256(append(append([]byte(nil), authData...), clientHash[:]...))
	octetDER, err := asn1.Marshal(expectedNonce[:])
	if err != nil {
		t.Fatalf("marshal apple nonce octet: %v", err)
	}
	taggedDER, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 1, IsCompound: true, Bytes: octetDER})
	if err != nil {
		t.Fatalf("marshal apple nonce tagged: %v", err)
	}
	extDER, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: taggedDER})
	if err != nil {
		t.Fatalf("marshal apple nonce seq: %v", err)
	}

	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "Test Apple App Attest Cred"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtraExtensions: []pkix.Extension{{
			Id:    asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 8, 2},
			Value: extDER,
		}},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create apple leaf cert: %v", err)
	}
	ecdhPub, err := leafKey.PublicKey.ECDH()
	if err != nil {
		t.Fatalf("leaf ECDH: %v", err)
	}

	var cbor bytes.Buffer
	cborWriteHead(&cbor, 5, 3) // map(3)
	cborWriteHead(&cbor, 3, 3)
	cbor.WriteString("fmt")
	cborWriteHead(&cbor, 3, uint64(len("apple-appattest")))
	cbor.WriteString("apple-appattest")
	cborWriteHead(&cbor, 3, uint64(len("authData")))
	cbor.WriteString("authData")
	cborWriteHead(&cbor, 2, uint64(len(authData)))
	cbor.Write(authData)
	cborWriteHead(&cbor, 3, uint64(len("attStmt")))
	cbor.WriteString("attStmt")
	cborWriteHead(&cbor, 5, 1) // map(1)
	cborWriteHead(&cbor, 3, 3)
	cbor.WriteString("x5c")
	cborWriteHead(&cbor, 4, 1) // array(1)
	cborWriteHead(&cbor, 2, uint64(len(leafDER)))
	cbor.Write(leafDER)

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return roots, ecdhPub.Bytes(), cbor.Bytes()
}

func buildTestAndroidStrongBoxAttest(t *testing.T, nonce []byte, now time.Time) (*x509.CertPool, []byte, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate android root key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "Test Android Hardware Attestation Root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create android root cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse android root cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate android leaf key: %v", err)
	}
	emptySeq := asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true}
	keyDescDER, err := asn1.Marshal(struct {
		AttestationVersion       int
		AttestationSecurityLevel asn1.Enumerated
		KeymasterVersion         int
		KeymasterSecurityLevel   asn1.Enumerated
		AttestationChallenge     []byte
		UniqueID                 []byte
		SoftwareEnforced         asn1.RawValue
		TeeEnforced              asn1.RawValue
	}{
		AttestationVersion:       300,
		AttestationSecurityLevel: 2, // StrongBox
		KeymasterVersion:         300,
		KeymasterSecurityLevel:   2, // StrongBox
		AttestationChallenge:     nonce,
		UniqueID:                 nil,
		SoftwareEnforced:         emptySeq,
		TeeEnforced:              emptySeq,
	})
	if err != nil {
		t.Fatalf("marshal android key description: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11),
		Subject:      pkix.Name{CommonName: "Test Android StrongBox Key"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtraExtensions: []pkix.Extension{{
			Id:    asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17},
			Value: keyDescDER,
		}},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create android leaf cert: %v", err)
	}
	ecdhPub, err := leafKey.PublicKey.ECDH()
	if err != nil {
		t.Fatalf("android leaf ECDH: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return roots, ecdhPub.Bytes(), leafDER
}

// TestPhase0SecurityGateE2E exercises the Rev 3 Phase 0 security gate (#3370)
// and #3273 private-schema EPM isolation end to end across libp2p sync,
// storefront HTTP/Stripe/credits/IDOR, module-publish anti-replay, $EPM wire
// hygiene, and $TRE unified signing/hydration/revocation.
func TestPhase0SecurityGateE2E(t *testing.T) {
	tmpDir := t.TempDir()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("NewValidator: %v", err)
	}

	// 1. #3273: EPM.fbs in private_schemas MUST be refused anonymously on
	// BOTH FlatSQLSyncHandler (read-chunk, open-manifest, list-published) AND
	// SDSExchangeHandler (MsgSyncLog/fetch/query), while authorized peers pass.
	privStore, err := storage.NewFlatSQLStore(
		filepath.Join(tmpDir, "priv-store"),
		validator,
		storage.WithPrivateSchemas([]string{"EPM.fbs"}),
	)
	if err != nil {
		t.Fatalf("NewFlatSQLStore(private EPM): %v", err)
	}
	t.Cleanup(func() { _ = privStore.Close() })

	srvHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatalf("libp2p.New srvHost: %v", err)
	}
	t.Cleanup(func() { _ = srvHost.Close() })
	anonHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatalf("libp2p.New anonHost: %v", err)
	}
	t.Cleanup(func() { _ = anonHost.Close() })
	if err := anonHost.Connect(context.Background(), peer.AddrInfo{ID: srvHost.ID(), Addrs: srvHost.Addrs()}); err != nil {
		t.Fatalf("anonHost.Connect: %v", err)
	}

	syncH := protocol.NewFlatSQLSyncHandler(privStore)
	syncH.Register(srvHost)
	for _, op := range []string{syncwire.OpReadChunk, syncwire.OpOpenManifest, syncwire.OpListPublished} {
		s, err := anonHost.NewStream(context.Background(), srvHost.ID(), libp2pprotocol.ID(syncwire.ProtocolID(op)))
		if err != nil {
			t.Fatalf("NewStream(%s): %v", op, err)
		}
		reqFrame := syncwire.BuildQRP(syncwire.QRPFields{
			Kind:       syncwire.QRPKindRequest,
			SchemaName: "EPM.fbs",
			Limit:      10,
		})
		if _, err := s.Write(reqFrame); err != nil {
			t.Fatalf("Write(%s): %v", op, err)
		}
		_ = s.CloseWrite()
		respFrame, err := syncwire.ReadFrame(s, 64*1024)
		_ = s.Close()
		if err != nil {
			t.Fatalf("ReadFrame(%s): %v", op, err)
		}
		qrpResp, err := syncwire.ParseQRP(respFrame)
		if err != nil {
			t.Fatalf("ParseQRP(%s): %v", op, err)
		}
		if int8(qrpResp.KIND()) != syncwire.QRPKindError {
			t.Fatalf("#3273 FAIL: anonymous flatsql-sync %s on private EPM.fbs returned KIND=%d, want Error", op, qrpResp.KIND())
		}
	}

	exchH := protocol.NewSDSExchangeHandler(privStore, validator)
	srvHost.SetStreamHandler(protocol.SDSProtocolID, exchH.HandleStream)
	exchStream, err := anonHost.NewStream(context.Background(), srvHost.ID(), protocol.SDSProtocolID)
	if err != nil {
		t.Fatalf("NewStream(sds-exchange): %v", err)
	}
	// Send MsgQuery for private EPM.fbs as anonymous peer -> expect RespReject (0x00).
	schemaBytes := []byte("EPM.fbs")
	var wireBuf bytes.Buffer
	wireBuf.WriteByte(protocol.MsgQuery)
	_ = binary.Write(&wireBuf, binary.BigEndian, uint16(len(schemaBytes)))
	wireBuf.Write(schemaBytes)
	if _, err := exchStream.Write(wireBuf.Bytes()); err != nil {
		t.Fatalf("Write(MsgQuery EPM.fbs): %v", err)
	}
	_ = exchStream.CloseWrite()
	respCode := make([]byte, 1)
	if _, err := exchStream.Read(respCode); err != nil {
		t.Fatalf("Read(sds-exchange EPM.fbs): %v", err)
	}
	_ = exchStream.Close()
	if respCode[0] != protocol.RespReject {
		t.Fatalf("#3273 FAIL: anonymous sds-exchange MsgQuery on private EPM.fbs returned 0x%02x, want RespReject(0x%02x)", respCode[0], protocol.RespReject)
	}

	// 2. Storefront Phase 0 security gate (T-10): pricing, Stripe webhooks, refunds,
	// credits, nil-purchase IssueGrant, and authenticated IDOR ownership checks.
	t.Setenv("STRIPE_SECRET_KEY", "")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_phase0_test_secret")
	t.Setenv(storefront.DevPaymentsEnvVar, "")

	sfFlatStore, err := storage.NewFlatSQLStore(filepath.Join(tmpDir, "sf-flat"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore(storefront): %v", err)
	}
	t.Cleanup(func() { _ = sfFlatStore.Close() })
	sfStore, err := storefront.NewStore(sfFlatStore)
	if err != nil {
		t.Fatalf("storefront.NewStore: %v", err)
	}
	t.Cleanup(func() { _ = sfStore.Close() })

	_, listSignKey, _ := ed25519.GenerateKey(rand.Reader)
	_, grantSignKey, _ := ed25519.GenerateKey(rand.Reader)
	sfSvc, err := storefront.NewService(sfStore, "provider-a", listSignKey, grantSignKey, nil)
	if err != nil {
		t.Fatalf("storefront.NewService: %v", err)
	}
	sfPay := storefront.NewPaymentProcessor(sfStore, "provider-a")
	sfAPI := storefront.NewAPIHandler(sfSvc, nil, nil, sfPay, nil)

	authStore, err := auth.NewUserStore(filepath.Join(tmpDir, "sf-auth.db"), nil)
	if err != nil {
		t.Fatalf("auth.NewUserStore: %v", err)
	}
	t.Cleanup(func() { _ = authStore.Close() })
	sessStore, err := auth.NewSessionStore(authStore.DB())
	if err != nil {
		t.Fatalf("auth.NewSessionStore: %v", err)
	}
	for _, xpub := range []string{"provider-a", "buyer-a", "buyer-b"} {
		if err := authStore.AddUser(xpub, xpub, peers.Standard, ""); err != nil {
			t.Fatalf("AddUser(%s): %v", xpub, err)
		}
	}
	providerToken, err := sessStore.CreateSession("provider-a", peers.Standard, "127.0.0.1", "e2e", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession(provider-a): %v", err)
	}
	buyerAToken, err := sessStore.CreateSession("buyer-a", peers.Standard, "127.0.0.1", "e2e", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession(buyer-a): %v", err)
	}
	buyerBToken, err := sessStore.CreateSession("buyer-b", peers.Standard, "127.0.0.1", "e2e", time.Hour)
	if err != nil {
		t.Fatalf("CreateSession(buyer-b): %v", err)
	}
	sfAuth := auth.NewHandler(authStore, sessStore, time.Hour, "", "")
	sfMux := http.NewServeMux()
	sfAPI.RegisterRoutes(sfMux, sfAuth)
	sfSrv := httptest.NewServer(sfMux)
	t.Cleanup(sfSrv.Close)

	doJSON := func(method, path, token string, body any) *http.Response {
		var rdr bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&rdr).Encode(body)
		}
		req, _ := http.NewRequest(method, sfSrv.URL+path, &rdr)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "sdn_wallet_session", Value: token})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// 2a. Anonymous POST /api/storefront/listings must return 401.
	anonCreate := doJSON(http.MethodPost, "/api/storefront/listings", "", storefront.Listing{
		Title:   "Unauthorized Listing",
		Pricing: []storefront.PricingTier{{Name: "Pro", PriceAmount: 2900, PriceCurrency: "USD"}},
	})
	anonCreate.Body.Close()
	if anonCreate.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous POST /api/storefront/listings status=%d want 401", anonCreate.StatusCode)
	}

	// 2b. Authenticated provider-a creates listing; buyer-b cannot PATCH or DELETE it (403).
	createResp := doJSON(http.MethodPost, "/api/storefront/listings", providerToken, storefront.Listing{
		Title:       "SpaceAware Analysis Tier",
		Description: "v1",
		AccessType:  storefront.AccessTypeSubscription,
		Pricing:     []storefront.PricingTier{{Name: "Analysis", PriceAmount: 2900, PriceCurrency: "USD", DurationDays: 30}},
	})
	var createdListing storefront.Listing
	_ = json.NewDecoder(createResp.Body).Decode(&createdListing)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated || createdListing.ListingID == "" {
		t.Fatalf("provider POST listing status=%d id=%q", createResp.StatusCode, createdListing.ListingID)
	}
	idorPatch := doJSON(http.MethodPatch, "/api/storefront/listings/"+createdListing.ListingID, buyerBToken, map[string]string{"title": "Hijacked"})
	idorPatch.Body.Close()
	if idorPatch.StatusCode != http.StatusForbidden {
		t.Fatalf("IDOR PATCH listing status=%d want 403", idorPatch.StatusCode)
	}
	idorDel := doJSON(http.MethodDelete, "/api/storefront/listings/"+createdListing.ListingID, buyerBToken, nil)
	idorDel.Body.Close()
	if idorDel.StatusCode != http.StatusForbidden {
		t.Fatalf("IDOR DELETE listing status=%d want 403", idorDel.StatusCode)
	}
	// Owner PATCH persists to store.
	ownPatch := doJSON(http.MethodPatch, "/api/storefront/listings/"+createdListing.ListingID, providerToken, map[string]string{"description": "persisted-v2"})
	ownPatch.Body.Close()
	if ownPatch.StatusCode != http.StatusOK {
		t.Fatalf("owner PATCH listing status=%d want 200", ownPatch.StatusCode)
	}
	reloadedListing, _ := sfStore.GetListing(createdListing.ListingID)
	if reloadedListing == nil || reloadedListing.Description != "persisted-v2" {
		t.Fatalf("owner PATCH did not persist listing description: %+v", reloadedListing)
	}

	// 2c. Buyer-a creates a $29 (2900 cents) purchase; buyer-b cannot read or pay it (403).
	purResp := doJSON(http.MethodPost, "/api/storefront/purchases", buyerAToken, storefront.PurchaseRequest{
		ListingID:       createdListing.ListingID,
		TierName:        "Analysis",
		PaymentMethod:   storefront.PaymentMethodFiatStripe,
		PaymentAmount:   2900,
		PaymentCurrency: "USD",
	})
	var createdPur storefront.PurchaseRequest
	_ = json.NewDecoder(purResp.Body).Decode(&createdPur)
	purResp.Body.Close()
	if purResp.StatusCode != http.StatusCreated || createdPur.RequestID == "" {
		t.Fatalf("create purchase status=%d id=%q", purResp.StatusCode, createdPur.RequestID)
	}
	idorPurGet := doJSON(http.MethodGet, "/api/storefront/purchases/"+createdPur.RequestID, buyerBToken, nil)
	idorPurGet.Body.Close()
	if idorPurGet.StatusCode != http.StatusForbidden {
		t.Fatalf("IDOR GET purchase status=%d want 403", idorPurGet.StatusCode)
	}
	idorCredits := doJSON(http.MethodGet, "/api/storefront/credits/buyer-a", buyerBToken, nil)
	idorCredits.Body.Close()
	if idorCredits.StatusCode != http.StatusForbidden {
		t.Fatalf("IDOR GET credits status=%d want 403", idorCredits.StatusCode)
	}

	// 2d. Fiat payment intent fails closed without STRIPE_SECRET_KEY AND rejects price/price_id tampering.
	if _, err := sfPay.CreateFiatPaymentIntent(context.Background(), &storefront.FiatGatewayRequest{
		RequestID: createdPur.RequestID,
		Amount:    1, // price tamper!
		Currency:  "USD",
	}); err == nil {
		t.Fatalf("expected price-tampered CreateFiatPaymentIntent(amount=1) to fail")
	}
	if _, err := sfPay.CreateFiatPaymentIntent(context.Background(), &storefront.FiatGatewayRequest{
		RequestID:     createdPur.RequestID,
		StripePriceID: "price_attacker_1_cent",
	}); err == nil {
		t.Fatalf("expected client-supplied stripe_price_id to be rejected")
	}
	if _, err := sfPay.CreateFiatPaymentIntent(context.Background(), &storefront.FiatGatewayRequest{
		RequestID: createdPur.RequestID,
		Amount:    2900,
		Currency:  "USD",
	}); err == nil {
		t.Fatalf("expected missing STRIPE_SECRET_KEY without devPaymentsEnabled to fail closed (no pi_stub)")
	}

	// 2e. Stripe webhooks: unpaid ACH/SEPA rejected, underpaid rejected, paid succeeds, charge.refunded revokes grant + persists to FlatSQL.
	signStripe := func(payload []byte) string {
		ts := fmt.Sprintf("%d", time.Now().Unix())
		mac := hmac.New(sha256.New, []byte("whsec_phase0_test_secret"))
		mac.Write([]byte(ts))
		mac.Write([]byte("."))
		mac.Write(payload)
		return fmt.Sprintf("t=%s,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
	}
	postWebhook := func(evt map[string]any) *http.Response {
		raw, _ := json.Marshal(evt)
		req, _ := http.NewRequest(http.MethodPost, sfSrv.URL+"/api/storefront/payments/stripe/webhook", bytes.NewReader(raw))
		req.Header.Set("Stripe-Signature", signStripe(raw))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST webhook: %v", err)
		}
		return resp
	}

	// Unpaid ACH/SEPA checkout.session.completed (status="complete", payment_status="unpaid") must NOT issue a grant!
	unpaidResp := postWebhook(map[string]any{
		"id":   "evt_unpaid_ach_1",
		"type": "checkout.session.completed",
		"data": map[string]any{"object": map[string]any{
			"id":                  "cs_unpaid_1",
			"client_reference_id": createdPur.RequestID,
			"status":              "complete",
			"payment_status":      "unpaid",
			"amount_total":        2900,
			"currency":            "usd",
		}},
	})
	unpaidResp.Body.Close()
	if pAfterUnpaid, _ := sfStore.GetPurchaseRequest(createdPur.RequestID); pAfterUnpaid.GrantID != "" {
		t.Fatalf("unpaid ACH checkout.session.completed MUST NOT issue grant, got %q", pAfterUnpaid.GrantID)
	}

	// Underpaid webhook (amount_total=100 < 2900) must return 500/error and NOT issue a grant!
	underpaidResp := postWebhook(map[string]any{
		"id":   "evt_underpaid_1",
		"type": "checkout.session.completed",
		"data": map[string]any{"object": map[string]any{
			"id":                  "cs_underpaid_1",
			"client_reference_id": createdPur.RequestID,
			"status":              "complete",
			"payment_status":      "paid",
			"amount_total":        100,
			"currency":            "usd",
		}},
	})
	underpaidResp.Body.Close()
	if underpaidResp.StatusCode == http.StatusOK {
		t.Fatalf("underpaid Stripe webhook must be rejected, got 200")
	}

	// Full paid webhook issues the grant!
	paidResp := postWebhook(map[string]any{
		"id":   "evt_paid_full_1",
		"type": "checkout.session.completed",
		"data": map[string]any{"object": map[string]any{
			"id":                  "cs_paid_1",
			"client_reference_id": createdPur.RequestID,
			"payment_intent":      "pi_real_123",
			"status":              "complete",
			"payment_status":      "paid",
			"amount_total":        2900,
			"currency":            "usd",
		}},
	})
	paidResp.Body.Close()
	if paidResp.StatusCode != http.StatusOK {
		t.Fatalf("valid paid Stripe webhook status=%d want 200", paidResp.StatusCode)
	}
	pPaid, _ := sfStore.GetPurchaseRequest(createdPur.RequestID)
	if pPaid == nil || pPaid.GrantID == "" {
		t.Fatalf("valid paid Stripe webhook did not issue grant")
	}
	// Buyer-b cannot read buyer-a's grant (IDOR -> 403).
	idorGrantGet := doJSON(http.MethodGet, "/api/storefront/grants/"+pPaid.GrantID, buyerBToken, nil)
	idorGrantGet.Body.Close()
	if idorGrantGet.StatusCode != http.StatusForbidden {
		t.Fatalf("IDOR GET grant status=%d want 403", idorGrantGet.StatusCode)
	}

	// Charge refund webhook automatically revokes the grant and marks purchase Refunded.
	refundResp := postWebhook(map[string]any{
		"id":   "evt_refund_1",
		"type": "charge.refunded",
		"data": map[string]any{"object": map[string]any{
			"id":             "ch_123",
			"payment_intent": "pi_real_123",
		}},
	})
	refundResp.Body.Close()
	if refundResp.StatusCode != http.StatusOK {
		t.Fatalf("charge.refunded webhook status=%d want 200", refundResp.StatusCode)
	}
	revokedGrant, _ := sfStore.GetGrant(pPaid.GrantID)
	if revokedGrant == nil || revokedGrant.Status != storefront.GrantStatusRevoked {
		t.Fatalf("charge.refunded must revoke grant, got %+v", revokedGrant)
	}
	refundedPur, _ := sfStore.GetPurchaseRequest(createdPur.RequestID)
	if refundedPur == nil || refundedPur.Status != storefront.PurchaseStatusRefunded {
		t.Fatalf("charge.refunded must mark purchase Refunded, got %+v", refundedPur)
	}

	// 2f. IssueGrant refuses nonexistent purchase (no synthetic "buyer-"+id fallback) and
	// ProcessCreditsPayment charges actual purchase price (not hardcoded 100).
	if _, err := sfSvc.IssueGrant(context.Background(), "nonexistent-request-id"); err == nil {
		t.Fatalf("IssueGrant(nonexistent) must fail instead of minting synthetic buyer grant")
	}
	_ = sfStore.UpdateCreditsBalance("buyer-a", 500) // < 2900 price, > old 100 placeholder!
	credPur := &storefront.PurchaseRequest{
		ListingID:       createdListing.ListingID,
		TierName:        "Analysis",
		BuyerPeerID:     "buyer-a",
		PaymentMethod:   storefront.PaymentMethodSDNCredits,
		PaymentAmount:   2900,
		PaymentCurrency: "USD",
	}
	if err := sfSvc.CreatePurchaseRequest(context.Background(), credPur); err != nil {
		t.Fatalf("CreatePurchaseRequest(credits): %v", err)
	}
	if err := sfSvc.ProcessCreditsPayment(context.Background(), credPur.RequestID, "buyer-a"); err == nil {
		t.Fatalf("ProcessCreditsPayment must fail when balance(500) < actual price(2900)")
	}

	// 3. module-publish.v1 anti-replay and clock-skew freshness window (T-08).
	pubPub, pubPriv, _ := ed25519.GenerateKey(rand.Reader)
	pubAuth := func(xpub string) (license.ModulePublishPrincipal, error) {
		return license.ModulePublishPrincipal{
			XPub:             xpub,
			SigningPubKeyHex: hex.EncodeToString(pubPub),
			Admin:            true,
		}, nil
	}
	nowTime := time.Now().UTC()
	freshReq := license.ModulePublishRequest{
		Type:       license.ModulePublishRequestType,
		IssuedAtMs: nowTime.UnixMilli(),
		Nonce:      "nonce-phase0-unique-1",
		Modules: []license.ModulePublishEntry{{
			ID:              "com.test.phase0",
			Version:         "1.0.0",
			EncryptedBundle: []byte("ciphertext"),
			KeyMaterial:     make([]byte, 32),
		}},
	}
	if err := license.SignModulePublishRequest(&freshReq, "xpub-admin-1", pubPub, pubPriv); err != nil {
		t.Fatalf("SignModulePublishRequest: %v", err)
	}
	if err := license.VerifyModulePublishRequestAt(freshReq, pubAuth, nowTime); err != nil {
		t.Fatalf("fresh module-publish request must verify: %v", err)
	}
	if err := license.VerifyModulePublishRequestAt(freshReq, pubAuth, nowTime.Add(time.Second)); err == nil {
		t.Fatalf("T-08 FAIL: replayed module-publish nonce MUST be rejected")
	}
	staleReq := freshReq
	staleReq.Nonce = "nonce-phase0-stale-2"
	staleReq.IssuedAtMs = nowTime.Add(-10 * time.Minute).UnixMilli()
	_ = license.SignModulePublishRequest(&staleReq, "xpub-admin-1", pubPub, pubPriv)
	if err := license.VerifyModulePublishRequestAt(staleReq, pubAuth, nowTime); err == nil {
		t.Fatalf("T-08 FAIL: stale module-publish timestamp MUST be rejected")
	}

	// 4. $EPM wire hygiene: SIGNATURE_ALGORITHM emitted, CryptoKey.ALGORITHM set,
	// ZERO XPUB / KEY_ADDRESS on wire, omitted MULTIFORMAT_ADDRESS rejected.
	epmMaster := make([]byte, pqcrypto.MasterSeedSize)
	_, _ = rand.Read(epmMaster)
	epmPQ, _ := pqcrypto.DeriveIdentity(epmMaster, 0)
	_, epmEdPub, _ := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	epmPeer, _ := peer.IDFromPublicKey(epmEdPub)
	epmSvc := epm.NewService(nil, peers.NewRegistry(false, nil), epmPeer, "", filepath.Join(tmpDir, "epm-hygiene"))
	if err := epmSvc.SetPQIdentity(epmPQ); err != nil {
		t.Fatalf("SetPQIdentity: %v", err)
	}
	if err := epmSvc.Init(); err != nil {
		t.Fatalf("epmSvc.Init: %v", err)
	}
	wireEPM := epmSvc.GetNodeEPM()
	if err := epm.VerifyEPMSignature(wireEPM); err != nil {
		t.Fatalf("VerifyEPMSignature(wireEPM): %v", err)
	}
	recEPM := EPM.GetSizePrefixedRootAsEPM(wireEPM, 0)
	if gotAlg := string(recEPM.SIGNATURE_ALGORITHM()); gotAlg != "ml-dsa-65" {
		t.Fatalf("node PQ EPM SIGNATURE_ALGORITHM=%q want ml-dsa-65", gotAlg)
	}
	var ck EPM.CryptoKey
	for i := 0; i < recEPM.KEYSLength(); i++ {
		if recEPM.KEYS(&ck, i) {
			if len(ck.XPUB()) > 0 || len(ck.KEY_ADDRESS()) > 0 {
				t.Fatalf("wire EPM key[%d] leaked XPUB=%q or KEY_ADDRESS=%q", i, string(ck.XPUB()), string(ck.KEY_ADDRESS()))
			}
			if len(ck.ALGORITHM()) == 0 {
				t.Fatalf("wire EPM key[%d] missing ALGORITHM", i)
			}
		}
	}
	// EPM omitting MULTIFORMAT_ADDRESS MUST be rejected by VerifyAndStorePeerEPM.
	noAddrPub, noAddrPriv, _ := ed25519.GenerateKey(rand.Reader)
	buildNoAddrEPM := func(sigHex string) []byte {
		b := flatbuffers.NewBuilder(512)
		dnOff := b.CreateString("NoAddr")
		pkOff := b.CreateString(hex.EncodeToString(noAddrPub))
		algOff := b.CreateString("ed25519")
		EPM.CryptoKeyStart(b)
		EPM.CryptoKeyAddPUBLIC_KEY(b, pkOff)
		EPM.CryptoKeyAddALGORITHM(b, algOff)
		EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
		kOff := EPM.CryptoKeyEnd(b)
		EPM.EPMStartKEYSVector(b, 1)
		b.PrependUOffsetT(kOff)
		ksOff := b.EndVector(1)
		var sigOff flatbuffers.UOffsetT
		if sigHex != "" {
			sigOff = b.CreateString(sigHex)
		}
		EPM.EPMStart(b)
		EPM.EPMAddENTITY_TYPE(b, EPM.EntityTypeNode)
		EPM.EPMAddDN(b, dnOff)
		EPM.EPMAddKEYS(b, ksOff)
		EPM.EPMAddSIGNATURE_ALGORITHM(b, algOff)
		EPM.EPMAddSIGNATURE_TIMESTAMP(b, time.Now().Unix())
		if sigOff != 0 {
			EPM.EPMAddSIGNATURE(b, sigOff)
		}
		EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
		return append([]byte(nil), b.FinishedBytes()...)
	}
	unsignedNoAddr := buildNoAddrEPM("")
	noAddrPayload, _ := epm.EPMSigningPayload(unsignedNoAddr)
	signedNoAddr := buildNoAddrEPM(hex.EncodeToString(ed25519.Sign(noAddrPriv, noAddrPayload)))
	if err := epmSvc.VerifyAndStorePeerEPM(epmPeer, signedNoAddr); err == nil {
		t.Fatalf("VerifyAndStorePeerEPM must reject EPM omitting MULTIFORMAT_ADDRESS")
	}

	// 5. $TRE unified signing preimage, size-prefixed hydration, forged edge drop,
	// and BuildTrustGraphAt revocation ordering.
	tPriv, tPub, _ := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	tPeer, _ := peer.IDFromPublicKey(tPub)
	_, targetPub, _ := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	targetPeer, _ := peer.IDFromPublicKey(targetPub)

	grantT1, err := peers.SignGrant(tPriv, peers.Grant{
		Subject:  targetPeer,
		Level:    peers.Trusted,
		IssuedAt: nowTime.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("SignGrant(T1): %v", err)
	}
	revokeT2, err := peers.SignGrant(tPriv, peers.Grant{
		Subject:  targetPeer,
		Level:    peers.Never,
		IssuedAt: nowTime,
	})
	if err != nil {
		t.Fatalf("SignGrant(revoke T2): %v", err)
	}
	// Both orderings ([grant, revoke] and [revoke, grant]) must end with NO edge.
	for _, seq := range [][]peers.SignedGrant{{grantT1, revokeT2}, {revokeT2, grantT1}} {
		g, _ := peers.BuildTrustGraphAt(seq, nowTime.Add(time.Second))
		if _, ok := g.Edge(tPeer.String(), targetPeer.String()); ok {
			t.Fatalf("BuildTrustGraphAt failed to honor newer Never revocation")
		}
	}

	// Store a size-prefixed signed $TRE AND an unsigned forged $TRE in FlatSQL,
	// then verify LoadVerifiedGraph hydrates the signed one without crashing and
	// drops the forged one.
	treFlat, err := storage.NewFlatSQLStore(filepath.Join(tmpDir, "tre-flat"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore(tre): %v", err)
	}
	t.Cleanup(func() { _ = treFlat.Close() })
	validTRE, err := grantT1.MarshalBinary()
	if err != nil {
		t.Fatalf("grantT1.MarshalBinary: %v", err)
	}
	if _, err := treFlat.Store("TRE.fbs", validTRE, tPeer.String(), grantT1.Signature); err != nil {
		t.Fatalf("Store(valid size-prefixed TRE): %v", err)
	}
	forgedTRE, err := trust.EncodeEdgeFrame(trust.EdgeRecord{
		EdgeID: trust.EdgeRecordID(targetPeer.String(), tPeer.String()),
		Edge: trust.Edge{
			Truster:     targetPeer.String(),
			Trustee:     tPeer.String(),
			Weight:      1.0,
			UpdatedAtMs: nowTime.UnixMilli(),
		},
		ProviderPeerID:    targetPeer.String(),
		ProviderSignature: []byte("forged-signature-bytes"),
	})
	if err != nil {
		t.Fatalf("EncodeEdgeFrame(forged): %v", err)
	}
	if _, err := treFlat.Store("TRE.fbs", forgedTRE, targetPeer.String(), nil); err != nil {
		t.Fatalf("Store(forged TRE): %v", err)
	}
	treStore, err := trust.NewStoreWithFlatSQL(treFlat)
	if err != nil {
		t.Fatalf("NewStoreWithFlatSQL: %v", err)
	}
	verifiedGraph, err := treStore.LoadVerifiedGraph(func(rec trust.EdgeRecord) bool {
		if rec.ProviderPeerID == "" || rec.ProviderPeerID != rec.Truster || len(rec.ProviderSignature) == 0 {
			return false
		}
		payload, err := trust.EdgeSigningPayload(rec)
		if err != nil {
			return false
		}
		pid, err := peer.Decode(rec.Truster)
		if err != nil {
			return false
		}
		pub, err := pid.ExtractPublicKey()
		if err != nil || pub == nil {
			return false
		}
		ok, err := pub.Verify(payload, rec.ProviderSignature)
		return err == nil && ok
	})
	if err != nil {
		t.Fatalf("LoadVerifiedGraph crashed or failed on size-prefixed $TRE: %v", err)
	}
	if _, ok := verifiedGraph.Edge(tPeer.String(), targetPeer.String()); !ok {
		t.Fatalf("LoadVerifiedGraph dropped valid size-prefixed signed $TRE")
	}
	if _, ok := verifiedGraph.Edge(targetPeer.String(), tPeer.String()); ok {
		t.Fatalf("LoadVerifiedGraph admitted forged $TRE edge")
	}
}
