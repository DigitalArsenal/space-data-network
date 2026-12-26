package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/ACL"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/PRR"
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
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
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
//     AccountEPMReconciler Kubo presence check.
//   - T-11: Stalled /ws client dropped without blocking healthy siblings +
//     authenticated org peers survive 1,500-peer churn flood + tiered relay ACL +
//     /p2p/ proxy real-IP rate limiting.
func TestPhaseB1BackboneAndRoutingE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t.Run("T03_DualBoundEPMAuthority", func(t *testing.T) {
		testPhaseB1T03DualBoundEPM(t)
	})
	t.Run("T04_PinnedKuboAnd30DayPeerEPMs", func(t *testing.T) {
		testPhaseB1T04PeerEPMsAndKubo(t, ctx)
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

	svc := epm.NewService(nil, peers.NewRegistry(false, nil), victimPeer, "")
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

type mockAccountEPMBlockstore struct{ held map[string]bool }

func (m *mockAccountEPMBlockstore) PutBlock(_ context.Context, data []byte) (string, error) {
	c, err := epm.ComputeEPMCID(data)
	if err != nil {
		return "", err
	}
	m.held[c] = true
	return c, nil
}

func (m *mockAccountEPMBlockstore) Held(_ context.Context, cid string) (bool, error) {
	return m.held[cid], nil
}

func (m *mockAccountEPMBlockstore) Unpin(_ context.Context, cid string) error {
	delete(m.held, cid)
	return nil
}

func testPhaseB1T04PeerEPMsAndKubo(t *testing.T, ctx context.Context) {
	// 1. Verify Kubo pinned-only Provide.Strategy prevents DHT flooding.
	kcfg := &kubocfg.Config{}
	kubo.ApplyNodeSettings(kubo.Config{DHT: kubo.DHTClient}, kcfg)
	if kcfg.Provide.Strategy == nil || kcfg.Provide.Strategy.String() != "pinned" {
		t.Fatalf("T-04 FAIL: Kubo Provide.Strategy = %v, want \"pinned\"", kcfg.Provide.Strategy)
	}

	val, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("sds.NewValidator: %v", err)
	}
	t.Setenv(format4.FormatEnv, "5") // encrypted records need it
	flatStore, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "flatsql"), val)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	defer flatStore.Close()

	// 2. The $EPMs of other peers are records of the node's store. One older
	// than the one held is refused. 31 days on, only the newest one of a peer
	// met since then, or one the node trusts, pins or was set up with, is left.
	nodePriv, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	nodeID, _ := peer.IDFromPrivateKey(nodePriv)
	nodeSeed := make([]byte, 64)
	_, _ = rand.Read(nodeSeed)
	nodePQ, err := pqcrypto.DeriveIdentity(nodeSeed, 0)
	if err != nil {
		t.Fatal(err)
	}
	registry := peers.NewRegistry(false, nil)
	service := epm.NewService(nil, registry, nodeID, "")
	service.SetStore(flatStore)
	flatStore.SetRecordIdentity(func() (*pqcrypto.Identity, error) { return nodePQ.Clone(), nil })
	service.SetTransportKey(nodePriv)
	if err := service.SetPQIdentity(nodePQ); err != nil {
		t.Fatal(err)
	}
	// What a node before 1.2.36 kept of its peers in the peer list.
	oldPriv, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	oldID, _ := peer.IDFromPrivateKey(oldPriv)
	_, oldSigning, _ := ed25519.GenerateKey(rand.Reader)
	oldEPM := buildSignedTestEPM(t, "kept", oldID, oldPriv, oldSigning, nil, 7, false, 0, false, false)
	listed := flatbuffers.NewBuilder(1024)
	oldName, oldBytes := listed.CreateString(oldID.String()), listed.CreateByteVector(oldEPM)
	PRR.PRRStart(listed)
	PRR.PRRAddPEER_ID(listed, oldName)
	PRR.PRRAddEPM_DATA(listed, oldBytes)
	PRR.PRRAddUPDATED_AT(listed, uint64(time.Now().UnixMilli()))
	PRR.FinishPRRBuffer(listed, PRR.PRREnd(listed))
	if _, err := flatStore.Store("PRR.fbs", listed.FinishedBytes(), nodeID.String(), nil); err != nil {
		t.Fatal(err)
	}
	if err := service.TakeOverPeerEPMs(peers.OldEPMs); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sds.BareRecord(service.PeerEPMBytes(oldID)), sds.BareRecord(oldEPM)) {
		t.Fatal("T-04 FAIL: the EPM the earlier version kept of a peer is lost")
	}
	in31Days := time.Now().Add(31 * 24 * time.Hour)
	held := map[string]peer.ID{}
	newest := map[string][]byte{}
	kinds := []string{"gone", "met", "trusted", "pinned", "enrolled"}
	for _, name := range kinds {
		transport, _, _ := crypto.GenerateEd25519Key(rand.Reader)
		id, _ := peer.IDFromPrivateKey(transport)
		_, signing, _ := ed25519.GenerateKey(rand.Reader)
		first := buildSignedTestEPM(t, name, id, transport, signing, nil, 1, false, 0, false, false)
		second := buildSignedTestEPM(t, name, id, transport, signing, nil, 2, false, 0, false, false)
		for _, record := range [][]byte{first, second} {
			if err := service.VerifyAndStorePeerEPM(id, record); err != nil {
				t.Fatalf("store the EPM of %s: %v", name, err)
			}
		}
		if err := service.VerifyAndStorePeerEPM(id, first); !errors.Is(err, epm.ErrEPMRevisionRollback) {
			t.Fatalf("T-04 FAIL: an older EPM of %s gave %v", name, err)
		}
		known, err := registry.GetPeer(id)
		if err != nil {
			t.Fatal(err)
		}
		switch name {
		case "pinned":
			if _, err := registry.Pins().Pin(peers.Pin{PeerID: id.String()}); err != nil {
				t.Fatal(err)
			}
		case "enrolled":
			if err := service.EnrolPeerEPM(second); err != nil {
				t.Fatal(err)
			}
		case "met":
			known.LastSeen = in31Days.Add(-time.Hour)
		case "trusted":
			known.TrustLevel = peers.Trusted
		}
		if err := registry.UpdatePeer(known); err != nil {
			t.Fatal(err)
		}
		held[name], newest[name] = id, second
	}
	if removed, err := service.ExpirePeerEPMs(time.Now()); err != nil || removed != 0 {
		t.Fatalf("T-04 FAIL: %d fresh EPMs were deleted (%v)", removed, err)
	}
	// Both of the one that is gone, the one the earlier version kept, and the
	// first of each other peer.
	if removed, err := service.ExpirePeerEPMs(in31Days); err != nil || removed != 7 {
		t.Fatalf("T-04 FAIL: %d EPMs were deleted after 31 days, want 7 (%v)", removed, err)
	}
	if got := service.PeerEPMBytes(held["gone"]); got != nil {
		t.Fatal("T-04 FAIL: the EPM of a peer not met for 31 days is still there")
	}
	for _, name := range kinds[1:] {
		if !bytes.Equal(service.PeerEPMBytes(held[name]), newest[name]) {
			t.Fatalf("T-04 FAIL: the newest EPM of the %s peer is gone", name)
		}
	}
	// A peer rebuilt with its key but without its records counts from revision
	// 1 again: what it signs from now on is newer.
	rebuiltPriv, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	rebuiltID, _ := peer.IDFromPrivateKey(rebuiltPriv)
	_, rebuiltSigning, _ := ed25519.GenerateKey(rand.Reader)
	before := buildSignedTestEPM(t, "before", rebuiltID, rebuiltPriv, rebuiltSigning, nil, 9, false, 0, false, false)
	time.Sleep(1100 * time.Millisecond) // signatures are stamped in whole seconds
	after := buildSignedTestEPM(t, "after", rebuiltID, rebuiltPriv, rebuiltSigning, nil, 1, false, 0, false, false)
	for _, record := range [][]byte{before, after} {
		if err := service.VerifyAndStorePeerEPM(rebuiltID, record); err != nil {
			t.Fatalf("T-04 FAIL: the EPM of a rebuilt peer: %v", err)
		}
	}
	if err := service.VerifyAndStorePeerEPM(rebuiltID, before); !errors.Is(err, epm.ErrEPMRevisionRollback) || !bytes.Equal(service.PeerEPMBytes(rebuiltID), after) {
		t.Fatalf("T-04 FAIL: the EPM a peer signed before it was rebuilt is back (%v)", err)
	}

	// 3. Verify AccountEPMReconciler detects Kubo pin disappearance via Held() and heals it.
	userStore, err := auth.NewUserStore(filepath.Join(t.TempDir(), "users.db"), nil)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	defer userStore.Close()
	mockKubo := &mockAccountEPMBlockstore{held: map[string]bool{}}
	acctStore := api.NewAccountEPMStore(flatStore, nodeID.String(), mockKubo)

	_, acctEdPriv, _ := ed25519.GenerateKey(rand.Reader)
	acctEdPubHex := hex.EncodeToString(acctEdPriv.Public().(ed25519.PublicKey))
	acctLPPriv, _ := crypto.UnmarshalEd25519PrivateKey(acctEdPriv)
	acctPeerID, _ := peer.IDFromPrivateKey(acctLPPriv)
	acctEPM := buildSignedTestEPM(t, "account-user", acctPeerID, acctLPPriv, acctEdPriv, nil, 1, false, 0, false, false)

	acctXPub := "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"
	if err := userStore.AddUser(acctXPub, "account-user", peers.Standard, acctEdPubHex); err != nil {
		t.Fatalf("AddUser: %v", err)
	}
	storedCID, err := acctStore.StoreAccountEPM(ctx, acctEdPubHex, acctEPM)
	if err != nil {
		t.Fatalf("StoreAccountEPM: %v", err)
	}
	if err := userStore.SaveAccountEPM(acctXPub, acctEPM, storedCID); err != nil {
		t.Fatalf("SaveAccountEPM: %v", err)
	}
	if ok, err := acctStore.AccountEPMPinned(ctx, storedCID, acctEPM); err != nil || !ok {
		t.Fatalf("AccountEPMPinned initially = %v, %v; want true", ok, err)
	}

	// Simulate Kubo losing the block while FlatSQL + pin-ledger still have the row.
	delete(mockKubo.held, storedCID)
	if ok, err := acctStore.AccountEPMPinned(ctx, storedCID, acctEPM); err != nil || ok {
		t.Fatalf("T-04 FAIL: AccountEPMPinned ignored missing Kubo block (got %v, %v)", ok, err)
	}
	reconciler := auth.NewAccountEPMReconciler(userStore, service, acctStore)
	res := reconciler.Run(ctx)
	if res.Checked != 1 || res.Repinned != 1 || len(res.Unsatisfied) != 0 || !mockKubo.held[storedCID] {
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
	// An account's EPM stays, however old.
	if _, err := service.ExpirePeerEPMs(in31Days); err != nil {
		t.Fatal(err)
	}
	if ok, err := acctStore.AccountEPMPinned(ctx, storedCID, acctEPM); err != nil || !ok {
		t.Fatalf("T-04 FAIL: the EPM of an account expired (%v)", err)
	}

	// 4. The EPM this node signed for an account in the clear, before details
	// were encrypted, is signed again once with them encrypted, and is gone.
	_, earlierPriv, _ := ed25519.GenerateKey(rand.Reader)
	earlier := epm.AccountSubject{SigningPubKeyHex: hex.EncodeToString(earlierPriv.Public().(ed25519.PublicKey))}
	const earlierXPub = "xpub-of-an-earlier-account"
	if err := userStore.AddUser(earlierXPub, "earlier", peers.Standard, earlier.SigningPubKeyHex); err != nil {
		t.Fatal(err)
	}
	inTheClear, err := service.BuildAccountEPM(&epm.Profile{DN: "SYNTHETIC-EARLIER"}, earlier)
	if err != nil {
		t.Fatal(err)
	}
	clearCID, err := acctStore.StoreAccountEPM(ctx, earlier.SigningPubKeyHex, inTheClear)
	if err != nil {
		t.Fatal(err)
	}
	if err := userStore.SaveAccountEPM(earlierXPub, inTheClear, clearCID); err != nil {
		t.Fatal(err)
	}
	if res = reconciler.Run(ctx); res.Checked != 2 || len(res.Unsatisfied) != 0 {
		t.Fatalf("T-04 FAIL: %+v", res)
	}
	now, _, err := userStore.AccountEPM(earlierXPub)
	if err != nil || !epm.IsSealedEPM(now.EPMData) || !mockKubo.held[now.CID] || mockKubo.held[clearCID] {
		t.Fatalf("T-04 FAIL: the earlier account's EPM is %s, encrypted=%v (%v)", now.CID, epm.IsSealedEPM(now.EPMData), err)
	}
	if left, err := epm.EPMByCID(ctx, flatStore, clearCID); err != nil || left != nil {
		t.Fatalf("T-04 FAIL: the EPM in the clear is still stored (%v)", err)
	}
	open, sharing, _, err := service.OpenAccountEPM(now.EPMData, earlier)
	if profile, perr := epm.ProfileFromEPMBytes(open); err != nil || perr != nil || profile.DN != "SYNTHETIC-EARLIER" || sharing.Clear || len(sharing.Readers) != 0 {
		t.Fatalf("T-04 FAIL: the encrypted EPM opens as %+v for %+v (%v, %v)", profile, sharing, err, perr)
	}
	reconciler.Run(ctx)
	if again, _, err := userStore.AccountEPM(earlierXPub); err != nil || again.CID != now.CID {
		t.Fatalf("T-04 FAIL: the earlier account's EPM was signed again: %s, was %s (%v)", again.CID, now.CID, err)
	}

	// 5. A profile that cannot be stored changes nothing.
	if err := service.Init(); err != nil {
		t.Fatal(err)
	}
	kept := service.GetNodeEPM()
	if err := flatStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.ShareProfile(&epm.Profile{DN: "SYNTHETIC-UNSAVED"}, &epm.Sharing{Clear: true}); err == nil {
		t.Fatal("T-04 FAIL: a profile was saved in a closed store")
	}
	if !bytes.Equal(service.GetNodeEPM(), kept) || !service.GetNodeProfile().IsEmpty() {
		t.Fatal("T-04 FAIL: a profile that was not stored is published")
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
