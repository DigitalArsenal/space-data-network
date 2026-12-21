package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	// OrgClusterSecretsProtocolID delivers cloud/payment/OAuth secrets strictly
	// point-to-point from the Org Primary into each active cluster node's local
	// encrypted credstore using hybrid X25519+ML-KEM-768 encryption — NEVER via
	// the append-only Org IPFS Merkle-DAG (#3358, T-05).
	OrgClusterSecretsProtocolID = protocol.ID("/space-data-network/org-cluster-secrets/1.0.0")

	secretEnvelopeContext = "sdn/org-cluster-secret/v1"
	maxSecretFrameBytes   = 64 * 1024
)

var (
	ErrNodeNotActiveMember = errors.New("cluster: peer is not an active cluster member")
	ErrSecretEpochStale    = errors.New("cluster: stale secret rotation epoch")
)

// SecretSink persists a decrypted cluster secret into the receiving node's
// encrypted internal/credstore (never plaintext disk or IPFS DAG).
type SecretSink func(laneID string, epoch uint64, secretBytes []byte) error

// SealedSecretEnvelope is a point-to-point hybrid PQ ciphertext targeted to one
// active member node's X25519+ML-KEM-768 encryption public key.
type SealedSecretEnvelope struct {
	LaneID       string
	Epoch        uint64
	TargetPeerID string
	PQEnvelope   []byte
}

// OrgSecretDistributor manages point-to-point secret distribution and eviction
// rotation across active org cluster nodes (#3358, T-05).
type OrgSecretDistributor struct {
	mu             sync.RWMutex
	epoch          uint64
	activeMembers  map[peer.ID][]byte // peerID -> 1216-byte X25519+ML-KEM-768 pubkey
	evictedMembers map[peer.ID]uint64 // peerID -> epoch when evicted
	onRotation     []func(evicted peer.ID, newEpoch uint64)
}

// NewOrgSecretDistributor creates a point-to-point secret distributor.
func NewOrgSecretDistributor() *OrgSecretDistributor {
	return &OrgSecretDistributor{
		epoch:          1,
		activeMembers:  make(map[peer.ID][]byte),
		evictedMembers: make(map[peer.ID]uint64),
	}
}

// RegisterMember registers an active cluster node's hybrid PQ encryption key.
func (d *OrgSecretDistributor) RegisterMember(id peer.ID, hybridEncPub []byte) error {
	if id == "" || len(hybridEncPub) != pqcrypto.HybridPublicKeySize {
		return fmt.Errorf("cluster: invalid hybrid encryption public key (len=%d)", len(hybridEncPub))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.evictedMembers, id)
	d.activeMembers[id] = append([]byte(nil), hybridEncPub...)
	return nil
}

// OnRotation registers a hook invoked whenever a node is evicted and secret
// rotation is triggered (e.g., to rotate R2/S3/Stripe/OAuth keys).
func (d *OrgSecretDistributor) OnRotation(fn func(evicted peer.ID, newEpoch uint64)) {
	if d == nil || fn == nil {
		return
	}
	d.mu.Lock()
	d.onRotation = append(d.onRotation, fn)
	d.mu.Unlock()
}

// SealForMember encrypts plaintextSecret specifically to targetPeer using
// hybrid X25519+ML-KEM-768 + AES-256-GCM. Refuses evicted/unknown nodes.
func (d *OrgSecretDistributor) SealForMember(targetPeer peer.ID, laneID string, plaintextSecret []byte) (*SealedSecretEnvelope, error) {
	laneID = strings.TrimSpace(laneID)
	if laneID == "" || len(plaintextSecret) == 0 {
		return nil, errors.New("cluster: laneID and plaintextSecret required")
	}
	d.mu.RLock()
	pub, ok := d.activeMembers[targetPeer]
	epoch := d.epoch
	d.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNodeNotActiveMember, targetPeer)
	}
	aad := secretEnvelopeAAD(laneID, epoch, targetPeer.String())
	sealed, err := pqcrypto.EciesPQEncrypt(pub, aad, plaintextSecret)
	if err != nil {
		return nil, fmt.Errorf("cluster: hybrid seal secret: %w", err)
	}
	return &SealedSecretEnvelope{
		LaneID:       laneID,
		Epoch:        epoch,
		TargetPeerID: targetPeer.String(),
		PQEnvelope:   sealed,
	}, nil
}

// OpenSealedSecret decrypts a point-to-point SealedSecretEnvelope using the
// receiving node's hybrid X25519+ML-KEM-768 identity seed.
func OpenSealedSecret(env *SealedSecretEnvelope, id *pqcrypto.Identity, localPeerID peer.ID) ([]byte, error) {
	if env == nil || id == nil {
		return nil, errors.New("cluster: envelope and PQ identity required")
	}
	if env.TargetPeerID != localPeerID.String() {
		return nil, ErrNodeNotActiveMember
	}
	aad := secretEnvelopeAAD(env.LaneID, env.Epoch, env.TargetPeerID)
	return pqcrypto.EciesPQDecrypt(id.EncryptionSeed, aad, env.PQEnvelope)
}

// EvictAndRotate removes evictedPeer from the active cluster roster, bumps the
// secret epoch, invokes rotation hooks, and produces newly sealed secret
// envelopes strictly for the remaining active members.
func (d *OrgSecretDistributor) EvictAndRotate(
	evictedPeer peer.ID,
	rotatedSecrets map[string][]byte,
) (newEpoch uint64, envelopes map[peer.ID][]*SealedSecretEnvelope, err error) {
	d.mu.Lock()
	delete(d.activeMembers, evictedPeer)
	d.epoch++
	newEpoch = d.epoch
	d.evictedMembers[evictedPeer] = newEpoch
	hooks := append([]func(peer.ID, uint64){}, d.onRotation...)
	members := make(map[peer.ID][]byte, len(d.activeMembers))
	for pid, pub := range d.activeMembers {
		members[pid] = append([]byte(nil), pub...)
	}
	d.mu.Unlock()

	for _, hook := range hooks {
		hook(evictedPeer, newEpoch)
	}

	envelopes = make(map[peer.ID][]*SealedSecretEnvelope, len(members))
	for pid, pub := range members {
		for laneID, secret := range rotatedSecrets {
			aad := secretEnvelopeAAD(laneID, newEpoch, pid.String())
			sealed, sealErr := pqcrypto.EciesPQEncrypt(pub, aad, secret)
			if sealErr != nil {
				return newEpoch, nil, fmt.Errorf("seal rotated secret %s for %s: %w", laneID, pid, sealErr)
			}
			envelopes[pid] = append(envelopes[pid], &SealedSecretEnvelope{
				LaneID:       laneID,
				Epoch:        newEpoch,
				TargetPeerID: pid.String(),
				PQEnvelope:   sealed,
			})
		}
	}
	return newEpoch, envelopes, nil
}

// RegisterSecretReceiver mounts `/space-data-network/org-cluster-secrets/1.0.0`
// on a cluster member node, decrypting incoming PQ envelopes into sink (e.g.,
// internal/credstore) while rejecting stale epochs.
func RegisterSecretReceiver(h host.Host, id *pqcrypto.Identity, sink SecretSink) {
	if h == nil || id == nil || sink == nil {
		return
	}
	var mu sync.Mutex
	maxEpoch := uint64(0)
	h.SetStreamHandler(OrgClusterSecretsProtocolID, func(s network.Stream) {
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
		var frameLen uint32
		if err := binary.Read(s, binary.BigEndian, &frameLen); err != nil || frameLen == 0 || frameLen > maxSecretFrameBytes {
			_ = s.Reset()
			return
		}
		raw := make([]byte, frameLen)
		if _, err := io.ReadFull(s, raw); err != nil {
			_ = s.Reset()
			return
		}
		env, err := unmarshalSecretEnvelope(raw)
		if err != nil {
			writeClusterError(s, err.Error())
			return
		}
		mu.Lock()
		if env.Epoch < maxEpoch {
			mu.Unlock()
			writeClusterError(s, ErrSecretEpochStale.Error())
			return
		}
		mu.Unlock()
		plain, err := OpenSealedSecret(env, id, h.ID())
		if err != nil {
			writeClusterError(s, err.Error())
			return
		}
		if err := sink(env.LaneID, env.Epoch, plain); err != nil {
			writeClusterError(s, err.Error())
			return
		}
		mu.Lock()
		if env.Epoch > maxEpoch {
			maxEpoch = env.Epoch
		}
		mu.Unlock()
		writeFramed(s, []byte{0})
	})
}

// PushSealedSecret delivers env directly over libp2p to targetPeer.
func PushSealedSecret(ctx context.Context, h host.Host, targetPeer peer.ID, env *SealedSecretEnvelope) error {
	raw, err := marshalSecretEnvelope(env)
	if err != nil {
		return err
	}
	sCtx, cancel := context.WithTimeout(ctx, clusterWriteDeadline)
	defer cancel()
	s, err := h.NewStream(sCtx, targetPeer, OrgClusterSecretsProtocolID)
	if err != nil {
		return err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
	writeFramed(s, raw)
	var respLen uint32
	if err := binary.Read(s, binary.BigEndian, &respLen); err != nil || respLen == 0 || respLen > 4096 {
		return errors.New("cluster: invalid secret push response")
	}
	resp := make([]byte, respLen)
	if _, err := io.ReadFull(s, resp); err != nil {
		return err
	}
	if resp[0] != 0 {
		msg, _ := readBinStr(bytes.NewReader(resp[1:]))
		return fmt.Errorf("cluster: secret push rejected: %s", msg)
	}
	return nil
}

func secretEnvelopeAAD(laneID string, epoch uint64, targetPeerID string) []byte {
	return []byte(fmt.Sprintf("%s|%s|%d|%s", secretEnvelopeContext, strings.TrimSpace(laneID), epoch, strings.TrimSpace(targetPeerID)))
}

func marshalSecretEnvelope(env *SealedSecretEnvelope) ([]byte, error) {
	if env == nil {
		return nil, errors.New("cluster: nil secret envelope")
	}
	var buf bytes.Buffer
	writeBinStr(&buf, env.LaneID)
	_ = binary.Write(&buf, binary.BigEndian, env.Epoch)
	writeBinStr(&buf, env.TargetPeerID)
	writeBinBytes(&buf, env.PQEnvelope)
	return buf.Bytes(), nil
}

func unmarshalSecretEnvelope(raw []byte) (*SealedSecretEnvelope, error) {
	r := bytes.NewReader(raw)
	lane, err := readBinStr(r)
	if err != nil {
		return nil, err
	}
	var epoch uint64
	if err := binary.Read(r, binary.BigEndian, &epoch); err != nil {
		return nil, err
	}
	target, err := readBinStr(r)
	if err != nil {
		return nil, err
	}
	pqEnv, err := readBinBytes(r)
	if err != nil {
		return nil, err
	}
	return &SealedSecretEnvelope{
		LaneID:       lane,
		Epoch:        epoch,
		TargetPeerID: target,
		PQEnvelope:   pqEnv,
	}, nil
}

func writeBinBytes(buf *bytes.Buffer, b []byte) {
	_ = binary.Write(buf, binary.BigEndian, uint32(len(b)))
	buf.Write(b)
}

func readBinBytes(r *bytes.Reader) ([]byte, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || int(n) > r.Len() {
		return nil, errors.New("invalid binary slice")
	}
	out := make([]byte, n)
	if _, err := r.Read(out); err != nil {
		return nil, err
	}
	return out, nil
}
