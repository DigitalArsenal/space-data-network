package epm

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
)

const (
	// EPMExchangeProtocolID is the libp2p protocol for EPM exchange.
	EPMExchangeProtocolID = protocol.ID("/spacedatanetwork/epm-exchange/1.0.0")

	// streamReadDeadline is the max time to wait for a request.
	streamReadDeadline = 15 * time.Second
	// streamWriteDeadline is the max time to send a response.
	streamWriteDeadline = 10 * time.Second
	// MaxEPMSize bounds an EPM on the wire: maxOpenEPMSize and, when it is
	// encrypted, the key wraps of 64 readers.
	MaxEPMSize = 192 * 1024
	// maxOpenEPMSize bounds an EPM in the clear.
	maxOpenEPMSize = 64 * 1024

	// Status codes
	statusOK       uint32 = 0
	statusNotFound uint32 = 1
	statusError    uint32 = 2
)

// RegisterProtocol registers the EPM exchange stream handler on the host.
func (s *Service) RegisterProtocol(h host.Host) {
	h.SetStreamHandler(EPMExchangeProtocolID, s.handleStream)
	log.Infof("Registered EPM exchange protocol: %s", EPMExchangeProtocolID)
}

// handleStream handles incoming EPM exchange requests.
//
// Wire format:
//   - Request: requestLen(4 LE) + requestData(N)
//     If requestLen == 0: "send me your EPM"
//     If requestLen > 0: requestData is a peer ID string for "send me their EPM"
//   - Response: statusCode(4 LE) + epmLen(4 LE) + epmBytes(N)
func (s *Service) handleStream(stream network.Stream) {
	defer stream.Close()

	remotePeer := stream.Conn().RemotePeer().ShortString()
	defer func() {
		if r := recover(); r != nil {
			_ = stream.Reset()
			log.Errorf("epm-exchange request from %s refused: handler panicked: %v\n%s", remotePeer, r, debug.Stack())
		}
	}()

	// Read request
	_ = stream.SetReadDeadline(time.Now().Add(streamReadDeadline))

	var reqLen uint32
	if err := binary.Read(stream, binary.LittleEndian, &reqLen); err != nil {
		_ = stream.Reset()
		log.Warnf("epm-exchange request from %s refused: invalid header: %v", remotePeer, err)
		return
	}

	var epmData []byte

	if reqLen == 0 {
		// Client wants our EPM
		epmData = s.GetNodeEPM()
		if epmData == nil {
			s.writeResponse(stream, statusNotFound, nil, remotePeer)
			return
		}
	} else if reqLen <= 128 {
		// Client wants a specific peer's EPM
		peerIDBytes := make([]byte, reqLen)
		if _, err := io.ReadFull(stream, peerIDBytes); err != nil {
			_ = stream.Reset()
			log.Warnf("epm-exchange request from %s refused: truncated peer ID: %v", remotePeer, err)
			return
		}

		targetPeerID, err := peer.Decode(string(peerIDBytes))
		if err != nil {
			log.Warnf("epm-exchange request from %s refused: invalid peer ID", remotePeer)
			s.writeResponse(stream, statusError, nil, remotePeer)
			return
		}

		// Look up peer's EPM in TTL store first, then peer registry.
		epmData = s.PeerEPMBytes(targetPeerID)
		if len(epmData) == 0 {
			s.writeResponse(stream, statusNotFound, nil, remotePeer)
			return
		}
	} else {
		log.Warnf("epm-exchange: invalid request length %d from %s", reqLen, remotePeer)
		s.writeResponse(stream, statusError, nil, remotePeer)
		return
	}

	s.writeResponse(stream, statusOK, epmData, remotePeer)
}

// writeResponse sends a response back over the stream.
func (s *Service) writeResponse(stream network.Stream, status uint32, data []byte, remotePeer string) {
	_ = stream.SetWriteDeadline(time.Now().Add(streamWriteDeadline))

	header := make([]byte, 8)
	binary.LittleEndian.PutUint32(header[0:4], status)
	binary.LittleEndian.PutUint32(header[4:8], uint32(len(data)))

	if _, err := stream.Write(header); err != nil {
		log.Debugf("epm-exchange: write header to %s failed: %v", remotePeer, err)
		return
	}
	if len(data) > 0 {
		if _, err := stream.Write(data); err != nil {
			log.Debugf("epm-exchange: write data to %s failed: %v", remotePeer, err)
			return
		}
	}

	log.Debugf("epm-exchange: sent %d bytes (status=%d) to %s", len(data), status, remotePeer)
}

// RequestPeerEPM opens a stream to a remote peer and requests their EPM.
// On success, it stores the EPM in the peer registry.
func (s *Service) RequestPeerEPM(ctx context.Context, h host.Host, target peer.ID) (err error) {
	var stream network.Stream
	defer func() {
		if r := recover(); r != nil {
			if stream != nil {
				_ = stream.Reset()
			}
			log.Errorf("epm-exchange reply from %s refused: handler panicked: %v\n%s", target, r, debug.Stack())
			err = fmt.Errorf("epm-exchange: malformed EPM from %s", target.ShortString())
		}
		if stream != nil {
			_ = stream.Close()
		}
	}()
	streamCtx, cancel := context.WithTimeout(ctx, streamReadDeadline+streamWriteDeadline)
	defer cancel()

	stream, err = h.NewStream(streamCtx, target, EPMExchangeProtocolID)
	if err != nil {
		return err
	}
	// Send request (len=0 means "send me yours")
	_ = stream.SetWriteDeadline(time.Now().Add(streamWriteDeadline))
	header := make([]byte, 4)
	binary.LittleEndian.PutUint32(header, 0)
	if _, err := stream.Write(header); err != nil {
		return err
	}

	// Read response
	_ = stream.SetReadDeadline(time.Now().Add(streamReadDeadline))

	var respHeader [8]byte
	if _, err := io.ReadFull(stream, respHeader[:]); err != nil {
		_ = stream.Reset()
		log.Warnf("epm-exchange reply from %s refused: invalid header: %v", target, err)
		return err
	}

	status := binary.LittleEndian.Uint32(respHeader[0:4])
	dataLen := binary.LittleEndian.Uint32(respHeader[4:8])

	if dataLen > MaxEPMSize {
		_ = stream.Reset()
		log.Warnf("epm-exchange reply from %s refused: EPM length %d exceeds %d", target, dataLen, MaxEPMSize)
		return nil
	}
	if status != statusOK || dataLen == 0 {
		return nil // peer doesn't have an EPM or returned error
	}

	epmData := make([]byte, dataLen)
	if _, err := io.ReadFull(stream, epmData); err != nil {
		_ = stream.Reset()
		log.Warnf("epm-exchange reply from %s refused: truncated EPM: %v", target, err)
		return err
	}

	// The bytes are the peer's: prove every offset in them is in range before
	// any accessor (VerifyEPMSignature walks ~30 of them) reads one.
	if err := s.VerifyAndStorePeerEPM(target, epmData); err != nil {
		if errors.Is(err, errMalformedEPMBuffer) {
			_ = stream.Reset()
		}
		log.Debugf("epm-exchange: rejecting EPM from %s: %v", target.ShortString(), err)
		return nil
	}
	return nil
}

var errMalformedEPMBuffer = errors.New("malformed EPM FlatBuffer")

// VerifyAndStorePeerEPM validates buffer safety, embedded signature, dual
// transport PeerID binding (T-03), and revision monotonicity for epmData, then
// files it as a record of the node's store, updates the peer registry
// metadata, and notifies onPeerEPMStored.
func (s *Service) VerifyAndStorePeerEPM(target peer.ID, epmData []byte) error {
	if len(epmData) == 0 || len(epmData) > MaxEPMSize {
		return fmt.Errorf("%w: size %d out of bounds", errMalformedEPMBuffer, len(epmData))
	}
	if err := VerifyEPMBuffer(epmData); err != nil {
		return fmt.Errorf("%w: %v", errMalformedEPMBuffer, err)
	}
	verified, err := VerifyPeerEPM(epmData, target, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("invalid peer EPM: %w", err)
	}
	target = verified.PeerID
	s.signers.add(epmData)
	saidBefore, orgBefore := ExtractPeerNameOrg(s.PeerEPMBytes(target))
	if err := s.savePeerEPM(verified, epmData); err != nil {
		return fmt.Errorf("store peer EPM: %w", err)
	}

	if s.registry == nil {
		if cb := s.peerEPMStoredCallback(); cb != nil {
			cb(target, append([]byte(nil), epmData...))
		}
		return nil
	}

	tp, err := s.registry.GetPeer(target)
	if err != nil {
		tp = &peers.TrustedPeer{
			ID:         target,
			TrustLevel: peers.Standard,
		}
		if addErr := s.registry.AddPeer(tp); addErr != nil {
			return fmt.Errorf("add peer %s: %w", target, addErr)
		}
		tp, _ = s.registry.GetPeer(target)
	}

	if tp != nil {
		identityChanged := ApplyEPMIdentityToPeer(tp, epmData)
		// A name the peer no longer states in the clear is not kept for it.
		name, org := ExtractPeerNameOrg(epmData)
		if name == "" && saidBefore != "" && tp.Name == saidBefore {
			tp.Name, identityChanged = "", true
		}
		if org == "" && orgBefore != "" && tp.Organization == orgBefore {
			tp.Organization, identityChanged = "", true
		}
		if tp.Metadata == nil {
			tp.Metadata = make(map[string]string)
		}
		prevCID := tp.Metadata["epm_cid"]
		tp.Metadata["epm_cid"] = verified.CID
		if prevCID == verified.CID && !identityChanged && tp.VCardData != "" {
			return nil
		}
		if vcardStr, err := vcard.EPMToVCard(epmData); err == nil {
			tp.VCardData = vcardStr
		}
		_ = s.registry.UpdatePeer(tp)
		if cb := s.peerEPMStoredCallback(); cb != nil {
			cb(target, append([]byte(nil), epmData...))
		}
		log.Infof("epm: stored verified EPM for peer %s (%d bytes, cid=%s)", target.ShortString(), len(epmData), verified.CID)
	}
	return nil
}
