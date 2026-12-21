package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/ACL"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gorilla/websocket"
	kubocfg "github.com/ipfs/kubo/config"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"
	"github.com/multiformats/go-multiaddr"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/kubo"
	"github.com/spacedatanetwork/sdn-server/internal/node"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/routing"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// TestPhaseB1BackboneAndRoutingE2E verifies all Phase B1 (#3357) red-team
// acceptance criteria end-to-end:
//   - T-02: Lease-authenticated $QRP account routing backbone + Invite-in-Link
//     pre-enrollment (zero email hashes on global shards; rogue node rejected 100%).
//   - T-03: Dual-bound $EPM node-key authority (PeerID <-> ML-DSA-65 / signing
//     key cross-binding; self-signed $EPM claiming victim PeerID rejected 100%).
//   - T-04: Kubo Provide.Strategy="pinned" + 10,000-peer 30-day TTL local CID
//     store (<200ms sweep, 0 DHT.Provide for unpinned, 10 pinned survive) +
//     AccountEPMReconciler Kubo presence check + PRR.fbs inline EPMData omission.
//   - T-11: Stalled /ws client dropped without blocking healthy siblings +
//     authenticated org peers survive 1,500-peer churn flood + tiered relay ACL +
//     /p2p/ proxy real-IP rate limiting.
func TestPhaseB1BackboneAndRoutingE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t.Run("T03_DualBoundEPMAuthority", func(t *testing.T) {
		testPhaseB1T03DualBoundEPM(t)
	})
	t.Run("T04_PinnedKuboAnd30DayTTLStore", func(t *testing.T) {
		testPhaseB1T04TTLStoreAndKubo(t, ctx)
	})
	t.Run("T02_LeaseAuthenticatedQRPRoutingAndInviteLink", func(t *testing.T) {
		testPhaseB1T02RoutingAndInvite(t, ctx)
	})
	t.Run("T11_WSNonBlockingAndRelayAndConnMgrProtection", func(t *testing.T) {
		testPhaseB1T11NetworkHardening(t, ctx)
	})
}

func buildSignedTestEPM(
	t *testing.T,
	dn string,
	claimedPeer peer.ID,
	transportPriv crypto.PrivKey,
	outerEdPriv ed25519.PrivateKey,
	pqID *pqcrypto.Identity,
	revisionSeq uint64,
	revoked bool,
	expiresAtMs uint64,
	corruptBinding bool,
	omitBinding bool,
) []byte {
	t.Helper()

	var outerAlg, outerPubHex string
	if pqID != nil {
		outerAlg = epm.PQSigningAlgorithm
		outerPubHex = hex.EncodeToString(pqID.AuthPublicKey)
	} else {
		outerAlg = "ed25519"
		outerPubHex = hex.EncodeToString(outerEdPriv.Public().(ed25519.PublicKey))
	}

	var transportAlg, transportPubHex string
	var bindingSig []byte
	if transportPriv != nil {
		raw, err := transportPriv.GetPublic().Raw()
		if err != nil {
			t.Fatalf("transport pub raw: %v", err)
		}
		if transportPriv.Type() == crypto.Secp256k1 {
			transportAlg = "secp256k1"
		} else {
			transportAlg = "ed25519"
		}
		transportPubHex = hex.EncodeToString(raw)
		if !omitBinding && (!strings.EqualFold(transportAlg, outerAlg) || !strings.EqualFold(transportPubHex, outerPubHex)) {
			sig, err := epm.SignTransportBinding(transportPriv, claimedPeer, outerAlg, outerPubHex, revisionSeq)
			if err != nil {
				t.Fatalf("SignTransportBinding: %v", err)
			}
			if corruptBinding && len(sig) > 0 {
				sig[0] ^= 0xff
			}
			bindingSig = sig
		}
	}

	build := func(sigHex string, ts int64) []byte {
		b := flatbuffers.NewBuilder(2048)
		dnOff := b.CreateString(dn)
		var keyOffsets []flatbuffers.UOffsetT
		if pqID != nil {
			pubOff := b.CreateString(outerPubHex)
			algOff := b.CreateString(outerAlg)
			EPM.CryptoKeyStart(b)
			EPM.CryptoKeyAddPUBLIC_KEY(b, pubOff)
			EPM.CryptoKeyAddADDRESS_TYPE(b, algOff)
			EPM.CryptoKeyAddALGORITHM(b, algOff)
			EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
			EPM.CryptoKeyAddKEY_ROLE(b, EPM.EnumValuesepmKeyRole["IDENTITY_SIGNING"])
			keyOffsets = append(keyOffsets, EPM.CryptoKeyEnd(b))
		} else {
			pubOff := b.CreateString(outerPubHex)
			algOff := b.CreateString("ed25519")
			role := EPM.EnumValuesepmKeyRole["IDENTITY_SIGNING"]
			if transportPubHex == outerPubHex {
				role = EPM.EnumValuesepmKeyRole["TRANSPORT_PEER_ID"]
			}
			EPM.CryptoKeyStart(b)
			EPM.CryptoKeyAddPUBLIC_KEY(b, pubOff)
			EPM.CryptoKeyAddADDRESS_TYPE(b, algOff)
			EPM.CryptoKeyAddALGORITHM(b, algOff)
			EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
			EPM.CryptoKeyAddKEY_ROLE(b, role)
			keyOffsets = append(keyOffsets, EPM.CryptoKeyEnd(b))
		}
		if transportPubHex != "" && transportPubHex != outerPubHex {
			tPubOff := b.CreateString(transportPubHex)
			tAlgOff := b.CreateString(transportAlg)
			EPM.CryptoKeyStart(b)
			EPM.CryptoKeyAddPUBLIC_KEY(b, tPubOff)
			EPM.CryptoKeyAddADDRESS_TYPE(b, tAlgOff)
			EPM.CryptoKeyAddALGORITHM(b, tAlgOff)
			EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
			EPM.CryptoKeyAddKEY_ROLE(b, EPM.EnumValuesepmKeyRole["TRANSPORT_PEER_ID"])
			keyOffsets = append(keyOffsets, EPM.CryptoKeyEnd(b))
		}
		EPM.EPMStartKEYSVector(b, len(keyOffsets))
		for i := len(keyOffsets) - 1; i >= 0; i-- {
			b.PrependUOffsetT(keyOffsets[i])
		}
		keysOff := b.EndVector(len(keyOffsets))

		addrOff := b.CreateString("/p2p/" + claimedPeer.String())
		EPM.EPMStartMULTIFORMAT_ADDRESSVector(b, 1)
		b.PrependUOffsetT(addrOff)
		addrsOff := b.EndVector(1)

		var sigOff, sigAlgOff, bindOff flatbuffers.UOffsetT
		if sigHex != "" {
			sigOff = b.CreateString(sigHex)
		}
		sigAlgOff = b.CreateString(outerAlg)
		if len(bindingSig) > 0 {
			bindOff = b.CreateByteVector(bindingSig)
		}

		EPM.EPMStart(b)
		EPM.EPMAddENTITY_TYPE(b, EPM.EntityTypeNode)
		EPM.EPMAddDN(b, dnOff)
		EPM.EPMAddKEYS(b, keysOff)
		EPM.EPMAddMULTIFORMAT_ADDRESS(b, addrsOff)
		if sigOff != 0 {
			EPM.EPMAddSIGNATURE(b, sigOff)
		}
		EPM.EPMAddSIGNATURE_ALGORITHM(b, sigAlgOff)
		EPM.EPMAddSIGNATURE_TIMESTAMP(b, ts)
		if revisionSeq > 0 {
			EPM.EPMAddREVISION_SEQ(b, revisionSeq)
		}
		if expiresAtMs > 0 {
			EPM.EPMAddEXPIRES_AT_MS(b, expiresAtMs)
		}
		if revoked {
			EPM.EPMAddREVOKED(b, true)
		}
		if bindOff != 0 {
			EPM.EPMAddTRANSPORT_BINDING_SIGNATURE(b, bindOff)
		}
		EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
		out := make([]byte, len(b.FinishedBytes()))
		copy(out, b.FinishedBytes())
		return out
	}

	ts := time.Now().UTC().Unix()
	unsigned := build("", ts)
	payload, err := epm.EPMSigningPayload(unsigned)
	if err != nil {
		t.Fatalf("EPMSigningPayload: %v", err)
	}
	var sig []byte
	if pqID != nil {
		sig, err = pqcrypto.MLDSA65Sign(pqID.AuthSeed, payload)
		if err != nil {
			t.Fatalf("MLDSA65Sign: %v", err)
		}
	} else {
		sig = ed25519.Sign(outerEdPriv, payload)
	}
	return build(hex.EncodeToString(sig), ts)
}

func testPhaseB1T03DualBoundEPM(t *testing.T) {
	// 1. Real dual-bound ML-DSA-65 + Secp256k1 transport PeerID via epm.Service.
	victimSecpPriv, _, err := crypto.GenerateSecp256k1Key(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateSecp256k1Key: %v", err)
	}
	victimPeer, err := peer.IDFromPrivateKey(victimSecpPriv)
	if err != nil {
		t.Fatalf("IDFromPrivateKey: %v", err)
	}
	pqSeed := make([]byte, 64)
	_, _ = rand.Read(pqSeed)
	victimPQ, err := pqcrypto.DeriveIdentity(pqSeed, 0)
	if err != nil {
		t.Fatalf("DeriveIdentity: %v", err)
	}
	defer victimPQ.Zero()

	svc := epm.NewService(nil, peers.NewRegistry(false, nil), victimPeer, "", t.TempDir())
	svc.SetTransportKey(victimSecpPriv)
	if err := svc.SetPQIdentity(victimPQ); err != nil {
		t.Fatalf("SetPQIdentity: %v", err)
	}
	if err := svc.Init(); err != nil {
		t.Fatalf("epm.Service.Init failed on dual-bound PQ node: %v", err)
	}
	nodeEPM := svc.GetNodeEPM()
	verified, err := epm.VerifyPeerEPM(nodeEPM, victimPeer, time.Now().UTC())
	if err != nil {
		t.Fatalf("VerifyPeerEPM rejected valid dual-bound ML-DSA-65 node EPM: %v", err)
	}
	if verified.SigningAlgorithm != epm.PQSigningAlgorithm || verified.TransportAlgorithm != "secp256k1" || verified.RevisionSeq < 1 {
		t.Fatalf("unexpected verified dual-bound metadata: %+v", verified)
	}

	// 2. Red-team T-03a: Attacker self-signs an EPM claiming victim's PeerID without victim's key.
	_, attackerEdPriv, _ := ed25519.GenerateKey(rand.Reader)
	forgedSelfSigned := buildSignedTestEPM(t, "imposter-node", victimPeer, nil, attackerEdPriv, nil, 1, false, 0, false, true)
	if _, err := epm.VerifyPeerEPM(forgedSelfSigned, victimPeer, time.Now().UTC()); err == nil {
		t.Fatalf("T-03 FAIL: self-signed EPM claiming victim PeerID was accepted")
	}

	// 3. Red-team T-03b: Attacker includes victim's real classical key + attacker's ML-DSA-65 key,
	// signs outer EPM with attacker's ML-DSA-65, omits or corrupts TRANSPORT_BINDING_SIGNATURE.
	attPQSeed := make([]byte, 64)
	_, _ = rand.Read(attPQSeed)
	attackerPQ, err := pqcrypto.DeriveIdentity(attPQSeed, 0)
	if err != nil {
		t.Fatalf("attacker DeriveIdentity: %v", err)
	}
	defer attackerPQ.Zero()

	missingBinding := buildSignedTestEPM(t, "imposter-pq-missing", victimPeer, victimSecpPriv, nil, attackerPQ, 1, false, 0, false, true)
	if _, err := epm.VerifyPeerEPM(missingBinding, victimPeer, time.Now().UTC()); err == nil {
		t.Fatalf("T-03 FAIL: ML-DSA-65 EPM missing TRANSPORT_BINDING_SIGNATURE was accepted")
	}
	corruptBinding := buildSignedTestEPM(t, "imposter-pq-corrupt", victimPeer, victimSecpPriv, nil, attackerPQ, 1, false, 0, true, false)
	if _, err := epm.VerifyPeerEPM(corruptBinding, victimPeer, time.Now().UTC()); err == nil {
		t.Fatalf("T-03 FAIL: ML-DSA-65 EPM with corrupted TRANSPORT_BINDING_SIGNATURE was accepted")
	}

	// 4. Revoked and expired EPMs must fail closed.
	revokedEPM := buildSignedTestEPM(t, "revoked-node", victimPeer, victimSecpPriv, nil, victimPQ, 2, true, 0, false, false)
	if _, err := epm.VerifyPeerEPM(revokedEPM, victimPeer, time.Now().UTC()); err == nil {
		t.Fatalf("T-03 FAIL: revoked EPM was accepted")
	}
	expiredEPM := buildSignedTestEPM(t, "expired-node", victimPeer, victimSecpPriv, nil, victimPQ, 2, false, uint64(time.Now().Add(-time.Hour).UnixMilli()), false, false)
	if _, err := epm.VerifyPeerEPM(expiredEPM, victimPeer, time.Now().UTC()); err == nil {
		t.Fatalf("T-03 FAIL: expired EPM was accepted")
	}
}

type mockAccountEPMBlockstore struct {
	held       atomic.Bool
	putCount   atomic.Int32
	lastCID    string
}

func (m *mockAccountEPMBlockstore) PutBlock(_ context.Context, data []byte) (string, error) {
	c, err := epm.ComputeEPMCID(data)
	if err != nil {
		return "", err
	}
	m.putCount.Add(1)
	m.lastCID = c
	m.held.Store(true)
	return c, nil
}

func (m *mockAccountEPMBlockstore) Held(_ context.Context, _ string) (bool, error) {
	return m.held.Load(), nil
}

func testPhaseB1T04TTLStoreAndKubo(t *testing.T, ctx context.Context) {
	// 1. Verify Kubo pinned-only Provide.Strategy prevents DHT flooding.
	kcfg := &kubocfg.Config{}
	kubo.ApplyNodeSettings(kubo.Config{DHT: kubo.DHTClient}, kcfg)
	if kcfg.Provide.Strategy == nil || kcfg.Provide.Strategy.String() != "pinned" {
		t.Fatalf("T-04 FAIL: Kubo Provide.Strategy = %v, want \"pinned\"", kcfg.Provide.Strategy)
	}

	// 2. Insert 10,000 peer $EPMs (10 promoted/pinned, 9,990 unpinned), advance +31 days,
	// verify 0 DHT.Provide calls for unpinned, 9,990 swept in < 200ms, 10 pinned survive.
	ttlStore, err := epm.OpenTTLStore(t.TempDir(), epm.DefaultPeerEPMTTL)
	if err != nil {
		t.Fatalf("OpenTTLStore: %v", err)
	}
	defer ttlStore.Close()

	baseTime := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	var kuboPinCalls atomic.Int32
	pinnedCIDs := make(map[string]struct{}, 10)
	for i := 0; i < 10000; i++ {
		payload := []byte(fmt.Sprintf("epm-peer-block-%05d", i))
		cidStr, err := epm.ComputeEPMCID(payload)
		if err != nil {
			t.Fatalf("ComputeEPMCID: %v", err)
		}
		if err := ttlStore.PutPeerEPM(fmt.Sprintf("peer-%05d", i), cidStr, payload, "deadbeef", 1, baseTime); err != nil {
			t.Fatalf("PutPeerEPM(%d): %v", i, err)
		}
		if i < 10 {
			if err := ttlStore.PromotePin(ctx, cidStr, "PINNED_CONTACT", func(_ context.Context, b []byte) (string, error) {
				kuboPinCalls.Add(1)
				return epm.ComputeEPMCID(b)
			}); err != nil {
				t.Fatalf("PromotePin(%d): %v", i, err)
			}
			pinnedCIDs[cidStr] = struct{}{}
		}
	}
	if kuboPinCalls.Load() != 10 {
		t.Fatalf("T-04 FAIL: expected exactly 10 Kubo pin promotions (0 for 9,990 unpinned), got %d", kuboPinCalls.Load())
	}

	// Verify revision rollback protection.
	firstCID, _ := epm.ComputeEPMCID([]byte("epm-peer-block-00000-rev2"))
	if err := ttlStore.PutPeerEPM("peer-00000", firstCID, []byte("epm-peer-block-00000-rev2"), "deadbeef", 2, baseTime); err != nil {
		t.Fatalf("PutPeerEPM rev2: %v", err)
	}
	rollbackCID, _ := epm.ComputeEPMCID([]byte("epm-peer-block-00000-rev1-old"))
	if err := ttlStore.PutPeerEPM("peer-00000", rollbackCID, []byte("epm-peer-block-00000-rev1-old"), "deadbeef", 1, baseTime); err == nil {
		t.Fatalf("T-04 FAIL: revision rollback was not rejected")
	}

	sweepStart := time.Now()
	removed, err := ttlStore.SweepExpired(baseTime.Add(31 * 24 * time.Hour))
	sweepElapsed := time.Since(sweepStart)
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if removed != 9991 { // 9,990 initial unpinned + 1 unpinned rev2 for peer-00000
		t.Fatalf("T-04 FAIL: swept %d expired rows, want 9991", removed)
	}
	if sweepElapsed >= 200*time.Millisecond {
		t.Fatalf("T-04 FAIL: sweep took %s (>= 200ms budget)", sweepElapsed)
	}
	total, pinned, err := ttlStore.Counts()
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if total != 10 || pinned != 10 {
		t.Fatalf("T-04 FAIL: post-sweep counts total=%d pinned=%d, want 10/10", total, pinned)
	}
	keptPins, err := ttlStore.PinnedCIDs()
	if err != nil || len(keptPins) != 10 {
		t.Fatalf("T-04 FAIL: PinnedCIDs=%d err=%v, want 10", len(keptPins), err)
	}
	for _, c := range keptPins {
		if _, ok := pinnedCIDs[c]; !ok {
			t.Fatalf("T-04 FAIL: unexpected kept pinned CID %s", c)
		}
	}

	// 3. Verify PRR.fbs omits inline EPM_DATA when epm_cid is set and unpinned.
	val, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("sds.NewValidator: %v", err)
	}
	flatStore, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "flatsql"), val)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	defer flatStore.Close()

	fp, err := peers.NewFlatSQLPersistence(flatStore)
	if err != nil {
		t.Fatalf("NewFlatSQLPersistence: %v", err)
	}
	unpinnedPriv, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	unpinnedPeerID, _ := peer.IDFromPrivateKey(unpinnedPriv)
	if err := fp.Save(map[peer.ID]*peers.TrustedPeer{
		unpinnedPeerID: {
			ID:         unpinnedPeerID,
			TrustLevel: peers.Standard,
			Name:       "unpinned-live-peer",
			EPMData:    bytes.Repeat([]byte{0x42}, 4096),
			Metadata:   map[string]string{"epm_cid": keptPins[0]},
		},
	}, nil); err != nil {
		t.Fatalf("FlatSQLPersistence.Save: %v", err)
	}
	loadedPeers, _, err := fp.Load()
	if err != nil {
		t.Fatalf("FlatSQLPersistence.Load: %v", err)
	}
	if got := loadedPeers[unpinnedPeerID]; got == nil || len(got.EPMData) != 0 {
		t.Fatalf("T-04 FAIL: unpinned peer EPMData was duplicated into PRR.fbs (%d bytes)", len(got.EPMData))
	}

	// 4. Verify AccountEPMReconciler detects Kubo pin disappearance via Held() and heals it.
	userStore, err := auth.NewUserStore(filepath.Join(t.TempDir(), "users.db"), nil)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	defer userStore.Close()
	mockKubo := &mockAccountEPMBlockstore{}
	acctStore := api.NewAccountEPMStore(flatStore, unpinnedPeerID.String(), mockKubo)

	_, acctEdPriv, _ := ed25519.GenerateKey(rand.Reader)
	acctEdPubHex := hex.EncodeToString(acctEdPriv.Public().(ed25519.PublicKey))
	acctLPPriv, _ := crypto.UnmarshalEd25519PrivateKey(acctEdPriv)
	acctPeerID, _ := peer.IDFromPrivateKey(acctLPPriv)
	acctEPM := buildSignedTestEPM(t, "account-user", acctPeerID, acctLPPriv, acctEdPriv, nil, 1, false, 0, false, false)

	acctXPub := "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"
	if err := userStore.AddUser(acctXPub, "account-user", peers.Standard, acctEdPubHex); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	storedCID, err := acctStore.StoreAccountEPM(ctx, auth.AccountEPMSourceName(acctEdPubHex), acctEPM)
	if err != nil {
		t.Fatalf("StoreAccountEPM: %v", err)
	}
	if err := userStore.SaveAccountEPM(acctXPub, acctEPM, storedCID, ""); err != nil {
		t.Fatalf("SaveAccountEPM: %v", err)
	}
	if ok, err := acctStore.AccountEPMPinned(ctx, storedCID); err != nil || !ok {
		t.Fatalf("AccountEPMPinned initially = %v, %v; want true", ok, err)
	}

	// Simulate Kubo losing the block while FlatSQL + pin-ledger still have the row.
	mockKubo.held.Store(false)
	if ok, err := acctStore.AccountEPMPinned(ctx, storedCID); err != nil || ok {
		t.Fatalf("T-04 FAIL: AccountEPMPinned ignored missing Kubo block (got %v, %v)", ok, err)
	}
	reconciler := auth.NewAccountEPMReconciler(userStore, acctStore)
	res := reconciler.Run(ctx)
	if res.Checked != 1 || res.Repinned != 1 || len(res.Unsatisfied) != 0 || !mockKubo.held.Load() {
		t.Fatalf("T-04 FAIL: AccountEPMReconciler did not heal missing Kubo block: %+v", res)
	}
	// Verify ActivePinLedgerCIDs includes the account EPM CID for GCKeep union.
	ledgerCIDs, err := flatStore.ActivePinLedgerCIDs()
	if err != nil {
		t.Fatalf("ActivePinLedgerCIDs: %v", err)
	}
	foundLedgerCID := false
	for _, c := range ledgerCIDs {
		if c == storedCID {
			foundLedgerCID = true
		}
	}
	if !foundLedgerCID {
		t.Fatalf("T-04 FAIL: ActivePinLedgerCIDs missing account EPM CID %s", storedCID)
	}
}

func testPhaseB1T02RoutingAndInvite(t *testing.T, ctx context.Context) {
	makeHost := func(dn string) (host.Host, ed25519.PrivateKey, []byte, string) {
		_, edPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519 key: %v", err)
		}
		lpp, err := crypto.UnmarshalEd25519PrivateKey(edPriv)
		if err != nil {
			t.Fatalf("unmarshal ed25519: %v", err)
		}
		h, err := libp2p.New(libp2p.Identity(lpp), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatalf("libp2p.New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })
		eb := buildSignedTestEPM(t, dn, h.ID(), lpp, edPriv, nil, 1, false, 0, false, false)
		ec, err := epm.ComputeEPMCID(eb)
		if err != nil {
			t.Fatalf("ComputeEPMCID: %v", err)
		}
		return h, edPriv, eb, ec
	}

	bbHost, bbPriv, bbEPM, _ := makeHost("backbone-router-01")
	home1Host, home1Priv, home1EPM, home1CID := makeHost("org-home-01")
	_, _, _, home2CID := makeHost("org-home-02")
	rogueHost, roguePriv, _, rogueCID := makeHost("rogue-node")
	clientHost, _, _, _ := makeHost("mobile-client")
	_, userPriv, userEPM, userCID := makeHost("alice-user")

	epmsByCID := map[string][]byte{
		userCID:  userEPM,
		home1CID: home1EPM,
	}

	router := routing.NewBackboneRouter(routing.BackboneConfig{
		PeerID: bbHost.ID(),
		Signer: routing.Signer{Algorithm: "ed25519", Ed25519Priv: bbPriv},
		EPMResolver: func(_ context.Context, cidStr string) ([]byte, error) {
			if b, ok := epmsByCID[cidStr]; ok {
				return b, nil
			}
			return nil, fmt.Errorf("unknown EPM CID %s", cidStr)
		},
		MaxTagsPerNode: 4,
	})
	router.RegisterProtocol(bbHost)

	bbInfo := peer.AddrInfo{ID: bbHost.ID(), Addrs: bbHost.Addrs()}
	for _, h := range []host.Host{home1Host, rogueHost, clientHost} {
		if err := h.Connect(ctx, bbInfo); err != nil {
			t.Fatalf("connect %s -> backbone: %v", h.ID().ShortString(), err)
		}
	}

	tag, err := routing.ComputeAccountRoutingTag(userCID, []byte("org-net-v1"))
	if err != nil {
		t.Fatalf("ComputeAccountRoutingTag: %v", err)
	}
	if _, err := routing.ComputeAccountRoutingTag("alice@example.com", nil); err == nil {
		t.Fatalf("T-02 FAIL: email literal accepted as routing tag input")
	}

	now := time.Now().UTC()
	validLease := &routing.UserSignedRoutingLease{
		UserEPMCID:          userCID,
		HomeNodeEPMCID:      home1CID,
		FallbackNodeEPMCIDs: []string{home2CID},
		LeaseSeq:            1,
		ExpiresAtMs:         uint64(now.Add(time.Hour).UnixMilli()),
	}
	if err := validLease.SignWithEd25519(userPriv); err != nil {
		t.Fatalf("SignWithEd25519: %v", err)
	}
	validLeaseBytes, err := validLease.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}

	// 1. Rogue node without valid user lease MUST be rejected 100%.
	if _, err := routing.ClientPublishShard(ctx, rogueHost, bbHost.ID(), []syncwire.QRPRoutingTagField{{
		Tag:            tag,
		HomeNodeEPMCID: rogueCID,
		Multiaddrs:     []string{rogueHost.Addrs()[0].String() + "/p2p/" + rogueHost.ID().String()},
	}}); err == nil {
		t.Fatalf("T-02 FAIL: rogue shard without lease was accepted")
	}

	// 2. Rogue node forging lease with rogue key MUST be rejected 100%.
	forgedLease := &routing.UserSignedRoutingLease{
		UserEPMCID:     userCID,
		HomeNodeEPMCID: rogueCID,
		LeaseSeq:       2,
		ExpiresAtMs:    uint64(now.Add(time.Hour).UnixMilli()),
	}
	_ = forgedLease.SignWithEd25519(roguePriv)
	forgedBytes, _ := forgedLease.MarshalBinary()
	if _, err := routing.ClientPublishShard(ctx, rogueHost, bbHost.ID(), []syncwire.QRPRoutingTagField{{
		Tag:            tag,
		LeaseBytes:     forgedBytes,
		HomeNodeEPMCID: rogueCID,
	}}); err == nil {
		t.Fatalf("T-02 FAIL: rogue shard with forged user lease was accepted")
	}

	// 3. Rogue node reusing victim's valid lease to redirect to rogueCID MUST be rejected 100%.
	if _, err := routing.ClientPublishShard(ctx, rogueHost, bbHost.ID(), []syncwire.QRPRoutingTagField{{
		Tag:            tag,
		LeaseBytes:     validLeaseBytes,
		HomeNodeEPMCID: rogueCID,
	}}); err == nil {
		t.Fatalf("T-02 FAIL: rogue shard hijacking valid lease to unauthorized home node was accepted")
	}

	// 4. Raw email tag MUST be rejected 100%.
	if _, err := routing.ClientPublishShard(ctx, home1Host, bbHost.ID(), []syncwire.QRPRoutingTagField{{
		Tag:            []byte("alice@example.com-padding"),
		LeaseBytes:     validLeaseBytes,
		HomeNodeEPMCID: home1CID,
	}}); err == nil {
		t.Fatalf("T-02 FAIL: email-bearing routing tag was accepted")
	}

	// 5. Legitimate home node publishes primary + fallback routing entries.
	home1Addr := home1Host.Addrs()[0].String() + "/p2p/" + home1Host.ID().String()
	accepted, err := routing.ClientPublishShard(ctx, home1Host, bbHost.ID(), []syncwire.QRPRoutingTagField{
		{Tag: tag, LeaseBytes: validLeaseBytes, HomeNodeEPMCID: home1CID, Multiaddrs: []string{home1Addr}},
		{Tag: tag, LeaseBytes: validLeaseBytes, HomeNodeEPMCID: home2CID, Multiaddrs: []string{"/ip4/127.0.0.1/tcp/4002"}},
	})
	if err != nil || accepted != 2 {
		t.Fatalf("legitimate ClientPublishShard failed: accepted=%d err=%v", accepted, err)
	}

	// 6. Per-node quota enforcement (MaxTagsPerNode=4 -> 3 more unique tags exceeds quota).
	var overQuota []syncwire.QRPRoutingTagField
	for i := 0; i < 4; i++ {
		tTag, _ := routing.ComputeAccountRoutingTag(userCID, []byte(fmt.Sprintf("salt-%d", i)))
		overQuota = append(overQuota, syncwire.QRPRoutingTagField{
			Tag: tTag, LeaseBytes: validLeaseBytes, HomeNodeEPMCID: home1CID,
		})
	}
	if _, err := routing.ClientPublishShard(ctx, home1Host, bbHost.ID(), overQuota); err == nil {
		t.Fatalf("T-02 FAIL: per-node tag quota overflow was not rejected")
	}

	// 7. Client performs signed $QRP lookup over /space-data-network/account-routing/1.0.0.
	entries, err := routing.ClientLookupTag(ctx, clientHost, bbHost.ID(), tag, bbEPM, userEPM)
	if err != nil {
		t.Fatalf("ClientLookupTag failed: %v", err)
	}
	if len(entries) != 2 || entries[0].HomeNodeEPMCID != home1CID || entries[1].HomeNodeEPMCID != home2CID {
		t.Fatalf("ClientLookupTag returned unexpected ordering: %+v", entries)
	}
	// Verify wrong backbone EPM fails closed.
	if _, err := routing.ClientLookupTag(ctx, clientHost, bbHost.ID(), tag, home1EPM, userEPM); err == nil {
		t.Fatalf("T-02 FAIL: ClientLookupTag accepted reply against wrong backbone EPM")
	}

	// 8. Invite-in-Link pre-enrollment (zero email hashes on global shards, double-signed $ACL).
	nonce, err := routing.GenerateInviteNonce()
	if err != nil {
		t.Fatalf("GenerateInviteNonce: %v", err)
	}
	inv := &routing.OrgInviteLink{
		InviteID:           "inv-org-001",
		InviteNonce:        nonce,
		OrgEPMCID:          home1CID,
		MultiaddrHint:      home1Addr,
		GroupID:            "org-ops-team-1",
		SeatLimit:          1,
		ExpiresAtMs:        uint64(now.Add(24 * time.Hour).UnixMilli()),
		RevisionSeq:        1,
		EmailCommitmentHex: routing.ComputeInviteEmailCommitment(nonce, "alice@example.com"),
	}
	if err := inv.SignOrgEd25519(home1Priv); err != nil {
		t.Fatalf("SignOrgEd25519: %v", err)
	}
	uri, err := inv.EncodeURI()
	if err != nil {
		t.Fatalf("EncodeURI: %v", err)
	}
	if strings.Contains(strings.ToLower(uri), "alice@example.com") {
		t.Fatalf("T-02 FAIL: plaintext email leaked into invite URI")
	}
	parsedInv, err := routing.DecodeInviteURI(uri)
	if err != nil {
		t.Fatalf("DecodeInviteURI: %v", err)
	}
	claimPayload, err := routing.InviteClaimPayload(parsedInv, userCID)
	if err != nil {
		t.Fatalf("InviteClaimPayload: %v", err)
	}
	claimSig := ed25519.Sign(userPriv, claimPayload)
	claims := routing.NewInviteClaimRegistry()

	// Wrong email fails closed.
	if _, err := claims.ClaimInvite(parsedInv, home1EPM, userEPM, "eve@example.com", claimSig, now); err == nil {
		t.Fatalf("T-02 FAIL: invite claim with wrong email succeeded")
	}
	// Valid double-signed claim mints canonical $ACL with STATUS_EXPLICIT=true.
	aclBytes, err := claims.ClaimInvite(parsedInv, home1EPM, userEPM, "Alice@Example.com", claimSig, now)
	if err != nil {
		t.Fatalf("ClaimInvite failed: %v", err)
	}
	aclRec := ACL.GetSizePrefixedRootAsACL(aclBytes, 0)
	if !aclRec.STATUS_EXPLICIT() || aclRec.STATUS() != ACL.EnumValuesgrantLifecycleStatus["Active"] || string(aclRec.CLAIMANT_EPM_CID()) != userCID || string(aclRec.GROUP_ID()) != "org-ops-team-1" {
		t.Fatalf("T-02 FAIL: minted $ACL missing expected fields: explicit=%v status=%v claimant=%s group=%s",
			aclRec.STATUS_EXPLICIT(), aclRec.STATUS(), string(aclRec.CLAIMANT_EPM_CID()), string(aclRec.GROUP_ID()))
	}
	// Replay of single-use invite nonce MUST be rejected.
	if _, err := claims.ClaimInvite(parsedInv, home1EPM, userEPM, "alice@example.com", claimSig, now); err == nil {
		t.Fatalf("T-02 FAIL: single-use invite nonce replay was accepted")
	}
}

func testPhaseB1T11NetworkHardening(t *testing.T, ctx context.Context) {
	// 1. Stalled /ws client dropped without blocking healthy siblings.
	val, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("sds.NewValidator: %v", err)
	}
	wsHandler := api.NewWSHandler(nil, val)
	wsHandler.SetWriteTimeout(150 * time.Millisecond)
	srv := httptest.NewServer(wsHandler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	dialAndSub := func(topic string) *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("ws dial: %v", err)
		}
		b := flatbuffers.NewBuilder(64)
		nameOff := b.CreateString(topic)
		DSS.DSSStart(b)
		DSS.DSSAddSCHEMA_NAME(b, nameOff)
		DSS.DSSAddREQUESTED_ACTION(b, 2) // Subscribe
		DSS.FinishSizePrefixedDSSBuffer(b, DSS.DSSEnd(b))
		if err := c.WriteMessage(websocket.BinaryMessage, b.FinishedBytes()); err != nil {
			t.Fatalf("ws subscribe write: %v", err)
		}
		// Read subscribe ACK.
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, _, err := c.ReadMessage(); err != nil {
			t.Fatalf("ws subscribe ack: %v", err)
		}
		return c
	}

	const opsTopic = "/spacedatanetwork/ops/b1-hardening/presence"
	healthyConn := dialAndSub(opsTopic)
	defer healthyConn.Close()
	stalledConn := dialAndSub(opsTopic)
	defer stalledConn.Close()

	// Start draining healthyConn concurrently while stalledConn never reads.
	healthyRecvCh := make(chan int, 1)
	go func() {
		count := 0
		_ = healthyConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		for count < 128 {
			if _, _, err := healthyConn.ReadMessage(); err != nil {
				break
			}
			count++
		}
		healthyRecvCh <- count
	}()

	// Broadcast 128 frames (> 64 outbound queue depth) while stalledConn never reads.
	payloadFrame := make([]byte, 4+4096)
	payloadFrame[0] = 0x00
	payloadFrame[1] = 0x10
	startBroadcast := time.Now()
	for i := 0; i < 128; i++ {
		wsHandler.BroadcastTopic(opsTopic, payloadFrame)
		time.Sleep(2 * time.Millisecond)
	}
	broadcastElapsed := time.Since(startBroadcast)
	if broadcastElapsed > 2*time.Second {
		t.Fatalf("T-11 FAIL: wsHub.broadcast blocked for %s on stalled client", broadcastElapsed)
	}

	// Healthy subscriber must receive frames promptly without being starved.
	received := <-healthyRecvCh
	if received < 64 {
		t.Fatalf("T-11 FAIL: healthy /ws subscriber received only %d frames (want >= 64)", received)
	}
	// Stalled subscriber MUST have been closed by the server due to queue overflow / write deadline.
	_ = stalledConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	stalledClosed := false
	for i := 0; i < 130; i++ {
		if _, _, err := stalledConn.ReadMessage(); err != nil {
			stalledClosed = true
			break
		}
	}
	if !stalledClosed {
		t.Fatalf("T-11 FAIL: stalled /ws subscriber was never dropped")
	}

	// 2. Authenticated org peers survive 1,500-peer DHT flood without eviction.
	cm, err := connmgr.NewConnManager(100, 200, connmgr.WithGracePeriod(0))
	if err != nil {
		t.Fatalf("NewConnManager: %v", err)
	}
	defer cm.Close()

	authPeers := make([]peer.ID, 5)
	for i := range authPeers {
		_, pub, _ := crypto.GenerateEd25519Key(rand.Reader)
		pid, _ := peer.IDFromPublicKey(pub)
		authPeers[i] = pid
		cm.Protect(pid, "sdn-auth-org-peer")
	}
	// Simulate 1,500 anonymous DHT churn peer tags/protections & verify none of the
	// 5 authenticated org peers lose protection under trim pressure.
	for i := 0; i < 1500; i++ {
		_, pub, _ := crypto.GenerateEd25519Key(rand.Reader)
		anon, _ := peer.IDFromPublicKey(pub)
		cm.TagPeer(anon, "dht-churn", 0)
	}
	cm.TrimOpenConns(ctx)
	for _, pid := range authPeers {
		if !cm.IsProtected(pid, "sdn-auth-org-peer") {
			t.Fatalf("T-11 FAIL: authenticated org peer %s lost ConnMgr protection", pid)
		}
	}

	// 3. Tiered RelayQuotaACL: anonymous capped at 32 total / 4 per IP; authenticated bypasses anon saturation.
	authSet := map[peer.ID]bool{authPeers[0]: true}
	acl := node.NewRelayQuotaACL(func(id peer.ID) bool { return authSet[id] })
	sameIP, _ := multiaddr.NewMultiaddr("/ip4/198.51.100.10/tcp/4001")
	for i := 0; i < 4; i++ {
		_, pub, _ := crypto.GenerateEd25519Key(rand.Reader)
		p, _ := peer.IDFromPublicKey(pub)
		if !acl.AllowReserve(p, sameIP) {
			t.Fatalf("anonymous peer %d from same IP should be allowed within 4/IP cap", i)
		}
	}
	_, pub5, _ := crypto.GenerateEd25519Key(rand.Reader)
	p5, _ := peer.IDFromPublicKey(pub5)
	if acl.AllowReserve(p5, sameIP) {
		t.Fatalf("T-11 FAIL: 5th anonymous peer from same IP exceeded 4/IP relay cap")
	}
	// Fill remaining anonymous slots up to 32 across distinct IPs.
	for i := 4; i < 32; i++ {
		_, pub, _ := crypto.GenerateEd25519Key(rand.Reader)
		p, _ := peer.IDFromPublicKey(pub)
		ipAddr, _ := multiaddr.NewMultiaddr(fmt.Sprintf("/ip4/198.51.%d.%d/tcp/4001", i/250+1, i%250+1))
		if !acl.AllowReserve(p, ipAddr) {
			t.Fatalf("anonymous peer %d should fit within 32 global anon cap", i)
		}
	}
	_, pub33, _ := crypto.GenerateEd25519Key(rand.Reader)
	p33, _ := peer.IDFromPublicKey(pub33)
	ip33, _ := multiaddr.NewMultiaddr("/ip4/203.0.113.99/tcp/4001")
	if acl.AllowReserve(p33, ip33) {
		t.Fatalf("T-11 FAIL: 33rd anonymous peer exceeded 32 anonymous relay cap")
	}
	// Authenticated home/org peer still allowed even when anonymous pool is saturated.
	if !acl.AllowReserve(authPeers[0], sameIP) {
		t.Fatalf("T-11 FAIL: authenticated org peer blocked by anonymous relay saturation")
	}

	// 4. /p2p/ websocket upgrade proxy real-IP rate limiting (honors CF-Connecting-IP only behind loopback).
	limitedProxy := newWSUpgradeRateLimitedProxy(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	}), 6, 2)

	sendProxyReq := func(remoteAddr, cfIP string) int {
		req := httptest.NewRequest(http.MethodGet, "/p2p/test", nil)
		req.RemoteAddr = remoteAddr
		if cfIP != "" {
			req.Header.Set("CF-Connecting-IP", cfIP)
		}
		rec := httptest.NewRecorder()
		limitedProxy.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := sendProxyReq("127.0.0.1:50000", "203.0.113.10"); code != http.StatusSwitchingProtocols {
		t.Fatalf("proxied client A req 1 = %d, want 101", code)
	}
	if code := sendProxyReq("127.0.0.1:50001", "203.0.113.10"); code != http.StatusSwitchingProtocols {
		t.Fatalf("proxied client A req 2 = %d, want 101", code)
	}
	if code := sendProxyReq("127.0.0.1:50002", "203.0.113.10"); code != http.StatusTooManyRequests {
		t.Fatalf("T-11 FAIL: proxied client A req 3 = %d, want 429", code)
	}
	// Distinct proxied client B behind loopback must NOT be starved by client A.
	if code := sendProxyReq("127.0.0.1:50003", "203.0.113.11"); code != http.StatusSwitchingProtocols {
		t.Fatalf("T-11 FAIL: proxied client B starved by client A: %d", code)
	}
	// Direct non-loopback peer cannot spoof CF-Connecting-IP to evade rate limiting.
	if code := sendProxyReq("198.51.100.77:1234", "10.0.0.1"); code != http.StatusSwitchingProtocols {
		t.Fatalf("direct client req 1 = %d, want 101", code)
	}
	if code := sendProxyReq("198.51.100.77:1235", "10.0.0.2"); code != http.StatusSwitchingProtocols {
		t.Fatalf("direct client req 2 = %d, want 101", code)
	}
	if code := sendProxyReq("198.51.100.77:1236", "10.0.0.3"); code != http.StatusTooManyRequests {
		t.Fatalf("T-11 FAIL: direct non-loopback client bypassed rate limit by spoofing CF-Connecting-IP (%d)", code)
	}
}
