package epm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/readbudget"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

const pnmSchema = "PNM.fbs"

const (
	pnmEPMFetchPerMinute = 10
	pnmEPMFetchBurst     = 20
)

// TopicPublisher is the interface for publishing to a PubSub topic.
type TopicPublisher interface {
	Publish(schema string, data []byte) error
}

// PublishEPM announces the current node EPM via PNM on the PubSub network.
// It computes a CID for the EPM data, signs it with the node's Ed25519 key,
// and publishes a PNM with FILE_ID="EPM".
func (s *Service) PublishEPM(ctx context.Context, publisher TopicPublisher) error {
	s.mu.RLock()
	epmData := s.published
	identity := s.identity
	peerID := s.peerID
	s.mu.RUnlock()

	if len(epmData) == 0 {
		return fmt.Errorf("no EPM data to publish")
	}

	epmCIDStr, err := ComputeEPMCID(epmData)
	if err != nil {
		return err
	}

	// Sign the CID with the node's signing key and NAME THE ALGORITHM THE KEY
	// ACTUALLY USES. This used to write "Ed25519" unconditionally while signing
	// with whatever key the node held; on an HD node that key is secp256k1, so
	// the record claimed an algorithm it was not signed with and every verifier
	// rejected it.
	var signatureHex string
	signatureTypeName := sds.SignatureTypeEd25519
	if identity != nil && identity.SigningPrivKey != nil {
		resolved, err := sds.SignatureTypeForPrivKey(identity.SigningPrivKey)
		if err != nil {
			return fmt.Errorf("EPM signing key: %w", err)
		}
		signatureTypeName = resolved
		sigBytes, err := identity.SigningPrivKey.Sign([]byte(epmCIDStr))
		if err != nil {
			log.Warnf("Failed to sign EPM CID: %v", err)
		} else {
			signatureHex = hex.EncodeToString(sigBytes)
		}
	}

	// Build PNM FlatBuffer
	builder := flatbuffers.NewBuilder(512)

	cidOffset := builder.CreateString(epmCIDStr)
	fileIDOffset := builder.CreateString("EPM")
	tsOffset := builder.CreateString(time.Now().UTC().Format(time.RFC3339))
	addrOffset := builder.CreateString(fmt.Sprintf("/p2p/%s", peerID.String()))
	sigOffset := builder.CreateString(signatureHex)
	sigTypeOffset := builder.CreateString(signatureTypeName)

	PNM.PNMStart(builder)
	PNM.PNMAddCID(builder, cidOffset)
	PNM.PNMAddFILE_ID(builder, fileIDOffset)
	PNM.PNMAddPUBLISH_TIMESTAMP(builder, tsOffset)
	PNM.PNMAddMULTIFORMAT_ADDRESS(builder, addrOffset)
	PNM.PNMAddSIGNATURE(builder, sigOffset)
	PNM.PNMAddSIGNATURE_TYPE(builder, sigTypeOffset)
	pnm := PNM.PNMEnd(builder)
	PNM.FinishSizePrefixedPNMBuffer(builder, pnm)

	data := make([]byte, len(builder.FinishedBytes()))
	copy(data, builder.FinishedBytes())

	if err := publisher.Publish(pnmSchema, data); err != nil {
		return fmt.Errorf("failed to publish EPM PNM: %w", err)
	}

	log.Infof("Published EPM to PubSub (CID: %s)", epmCIDStr)
	return nil
}

// ComputeEPMCID returns the deterministic raw CIDv1 used to identify an EPM
// payload in directory records and EPM PubSub announcements. An encrypted one
// is hashed as it is stored, without a size prefix.
func ComputeEPMCID(epmData []byte) (string, error) {
	if len(epmData) == 0 {
		return "", fmt.Errorf("no EPM data to publish")
	}
	if IsSealedEPM(epmData) {
		epmData = sds.BareRecord(epmData)
	}
	hash := sha256.Sum256(epmData)
	multihash, err := mh.Encode(hash[:], mh.SHA2_256)
	if err != nil {
		return "", fmt.Errorf("failed to encode multihash: %w", err)
	}
	return cid.NewCidV1(cid.Raw, multihash).String(), nil
}

// HandlePNMEPM processes an incoming PNM with FILE_ID="EPM".
// It verifies the PNM signature, enforces per-peer CID fetch rate limiting,
// verifies CID integrity + EPM signature + peer-ID binding, and stores the
// EPM in the peer registry.
func (s *Service) HandlePNMEPM(pnmData []byte, fromPeer string) {
	defer recoverIngress("EPM announcement", fromPeer)
	if err := verifyPNMBuffer(pnmData); err != nil {
		log.Warnf("Received malformed EPM announcement from %s: %v", fromPeer, err)
		return
	}
	pnm := PNM.GetSizePrefixedRootAsPNM(pnmData, 0)
	if pnm == nil {
		log.Warn("Received invalid PNM data")
		return
	}

	fileID := string(pnm.FILE_ID())
	if fileID != "EPM" {
		return // not an EPM announcement
	}

	epmCIDStr := string(pnm.CID())
	if epmCIDStr == "" {
		log.Warn("EPM PNM missing CID")
		return
	}
	pnmSigHex := string(pnm.SIGNATURE())
	if pnmSigHex == "" {
		log.Warnf("EPM PNM from %s rejected: missing signature", fromPeer)
		return
	}
	pnmSigBytes, err := decodeHexString(pnmSigHex)
	if err != nil || len(pnmSigBytes) == 0 {
		log.Warnf("EPM PNM from %s rejected: invalid signature encoding", fromPeer)
		return
	}

	var target peer.ID
	if fromPeer != "" {
		decoded, decErr := peer.Decode(fromPeer)
		if decErr != nil {
			log.Warnf("EPM PNM rejected: invalid sender peer ID %q", fromPeer)
			return
		}
		target = decoded
	}
	if addr := string(pnm.MULTIFORMAT_ADDRESS()); addr != "" && target != "" {
		expectedSuffix := "/p2p/" + target.String()
		if addr != expectedSuffix && !hasPeerSuffix(addr, target.String()) {
			log.Warnf("EPM PNM from %s rejected: MULTIFORMAT_ADDRESS %q does not match sender", fromPeer, addr)
			return
		}
	}

	if retry := s.pnmFetchBudget().Allow(target); retry > 0 {
		log.Warnf("EPM PNM from %s rate-limited (retry after %s)", fromPeer, retry)
		return
	}

	log.Debugf("Received EPM PNM from %s (CID: %s)", fromPeer, epmCIDStr)

	fetcher := s.cidFetcherFunc()
	if fetcher == nil {
		return
	}
	fetchCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	epmData, err := fetcher(fetchCtx, epmCIDStr)
	if err != nil {
		log.Debugf("EPM PNM CID fetch failed for %s (%s): %v", fromPeer, epmCIDStr, err)
		return
	}
	computedCID, err := ComputeEPMCID(epmData)
	if err != nil || computedCID != epmCIDStr {
		log.Warnf("EPM PNM CID mismatch from %s: announced %s, fetched %s", fromPeer, epmCIDStr, computedCID)
		return
	}
	if err := VerifyEPMBuffer(epmData); err != nil {
		log.Warnf("EPM PNM from %s rejected: malformed EPM buffer: %v", fromPeer, err)
		return
	}
	if err := verifyAnnouncementSignature(epmData, string(pnm.SIGNATURE_TYPE()), []byte(epmCIDStr), pnmSigBytes); err != nil {
		// Also accept a signature made by the sender's libp2p identity key if
		// it embeds a recoverable public key matching target.
		verifiedByPeerKey := false
		if target != "" {
			if pub, pkErr := target.ExtractPublicKey(); pkErr == nil && pub != nil {
				if ok, vErr := pub.Verify([]byte(epmCIDStr), pnmSigBytes); vErr == nil && ok {
					verifiedByPeerKey = true
				}
			}
		}
		if !verifiedByPeerKey {
			log.Warnf("EPM PNM from %s (%s) rejected: invalid PNM signature: %v", fromPeer, epmCIDStr, err)
			return
		}
	}
	if err := s.VerifyAndStorePeerEPM(target, epmData); err != nil {
		log.Warnf("EPM PNM verification rejected for %s (%s): %v", fromPeer, epmCIDStr, err)
		return
	}
}

func hasPeerSuffix(addr, peerID string) bool {
	return addr == "/p2p/"+peerID || addr == "/ipns/"+peerID ||
		len(addr) > len(peerID)+5 && (addr[len(addr)-len(peerID)-5:] == "/p2p/"+peerID || addr[len(addr)-len(peerID)-6:] == "/ipns/"+peerID)
}

func (s *Service) pnmFetchBudget() *readbudget.Budget {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pnmBudget == nil {
		s.pnmBudget = readbudget.New(time.Minute/pnmEPMFetchPerMinute, pnmEPMFetchBurst)
	}
	return s.pnmBudget
}

// StartAutoPublish runs a background goroutine that publishes the EPM
// on startup and every interval.
func (s *Service) StartAutoPublish(ctx context.Context, publisher TopicPublisher, interval time.Duration) {
	// Initial publish
	if err := s.PublishEPM(ctx, publisher); err != nil {
		log.Warnf("Initial EPM publish failed: %v", err)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.PublishEPM(ctx, publisher); err != nil {
				log.Debugf("EPM auto-publish failed: %v", err)
			}
		}
	}
}
