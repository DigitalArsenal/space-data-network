package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// MaxControlPlanePayloadBytes enforces the Rev 3 Tier 2/3 streaming plane
	// separation (#3358): IPFS GossipSub, Circuit Relay v2, FlatSQL control.db,
	// and format-5 mailbox slots carry ONLY compact control manifests ($PNM +
	// $DPM CID pointers <= 64 KiB), NEVER bulk sensor/satellite/RF payloads.
	MaxControlPlanePayloadBytes = 64 * 1024

	// ControlPlaneTransport values rejected for high-bitrate bulk data.
	TransportGossipSub    = "gossipsub"
	TransportCircuitRelay = "circuit_relay_v2"
	TransportControlDB    = "flatsql_control_db"
	TransportMailbox      = "format5_mailbox"

	// DataPlaneTransport values permitted for Tier 2/3 high-bitrate streams
	// (50 Mbps - 10+ Gbps).
	TransportDirectQUIC   = "direct_quic"
	TransportWebRTC       = "webrtc_datachannel"
	TransportRangeHTTP3   = "range_http3_object"
)

var (
	ErrControlPlanePayloadTooLarge = errors.New("storage: high-rate stream payload refused on control plane; use QUIC/WebRTC or range-addressed object chunks")
	ErrUnsupportedDataTransport    = errors.New("storage: unsupported high-rate data plane transport")
)

// StreamChunkManifest links one verifiable IPFS control-plane manifest ($DPM)
// to range-addressed bulk payload chunks on a Tier 2/3 data plane.
type StreamChunkManifest struct {
	StreamID       string
	Sequence       uint64
	ChunkCID       string
	BackendKind    string
	DataTransport  string
	AccessPolicy   string
	ByteLength     int64
	PublishedAtMs  int64
	DPMManifest    []byte
}

// ValidateControlPlaneAdmission refuses any bulk sensor/satellite/ground-station
// payload attempting to ride GossipSub, Circuit Relay v2, FlatSQL control.db,
// or format-5 mailbox slots (#3358).
func ValidateControlPlaneAdmission(transport string, payloadBytes int) error {
	switch strings.ToLower(strings.TrimSpace(transport)) {
	case TransportGossipSub, TransportCircuitRelay, TransportControlDB, TransportMailbox:
		if payloadBytes > MaxControlPlanePayloadBytes {
			return fmt.Errorf("%w: %d bytes on %s exceeds %d byte control-plane cap",
				ErrControlPlanePayloadTooLarge, payloadBytes, transport, MaxControlPlanePayloadBytes)
		}
		return nil
	case TransportDirectQUIC, TransportWebRTC, TransportRangeHTTP3:
		return nil
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedDataTransport, transport)
	}
}

// HighRateStreamPublisher publishes bulk sensor/RF/satellite payload chunks to
// a configured high-throughput object/CDN backend (R2/S3/CDN HTTP3 206) while
// emitting only compact verifiable CIDv1 $DPM manifests for the IPFS control plane.
type HighRateStreamPublisher struct {
	router         *PluggableStorageRouter
	providerEPMCID string
}

func NewHighRateStreamPublisher(router *PluggableStorageRouter, providerEPMCID string) *HighRateStreamPublisher {
	return &HighRateStreamPublisher{
		router:         router,
		providerEPMCID: strings.TrimSpace(providerEPMCID),
	}
}

// PublishChunk stores bulkChunk on backendKind (R2/S3/CDN_GATEWAY/KUBO) under
// dataTransport and returns a compact verifiable $DPM manifest safe for IPFS
// $PNM announcement.
func (p *HighRateStreamPublisher) PublishChunk(
	ctx context.Context,
	streamID string,
	seq uint64,
	backendKind string,
	dataTransport string,
	accessPolicy string,
	bulkChunk []byte,
) (*StreamChunkManifest, error) {
	if p == nil || p.router == nil {
		return nil, ErrBackendNotConfigured
	}
	if err := ValidateControlPlaneAdmission(dataTransport, len(bulkChunk)); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(dataTransport)) {
	case TransportDirectQUIC, TransportWebRTC, TransportRangeHTTP3:
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedDataTransport, dataTransport)
	}
	receipt, err := p.router.Upload(ctx, backendKind, accessPolicy, p.providerEPMCID, bulkChunk)
	if err != nil {
		return nil, err
	}
	if err := ValidateControlPlaneAdmission(TransportGossipSub, len(receipt.DPMBytes)); err != nil {
		return nil, err
	}
	return &StreamChunkManifest{
		StreamID:      strings.TrimSpace(streamID),
		Sequence:      seq,
		ChunkCID:      receipt.CID,
		BackendKind:   receipt.Backend,
		DataTransport: strings.ToLower(strings.TrimSpace(dataTransport)),
		AccessPolicy:  receipt.AccessPolicy,
		ByteLength:    receipt.ByteSize,
		PublishedAtMs: time.Now().UTC().UnixMilli(),
		DPMManifest:   receipt.DPMBytes,
	}, nil
}
