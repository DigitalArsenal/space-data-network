package cluster

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	mh "github.com/multiformats/go-multihash"
)

const (
	// OrgDAGSyncProtocolID serves signed hash-chained Org IPFS Merkle-DAG blocks
	// to follower read-replica Nodes 2..N (#3358, T-05).
	OrgDAGSyncProtocolID = protocol.ID("/space-data-network/org-cluster-dag/1.0.0")

	dagWireMagic     = "ODAG"
	dagWireVersion   = uint8(1)
	dagSignDomain    = "SDN-ORG-DAG-V1\x00"
	maxDAGNodeBytes  = 512 * 1024
)

var (
	ErrSecretForbiddenInDAG = errors.New("cluster: secrets are strictly forbidden in append-only Org IPFS Merkle-DAG")
	ErrDAGSignatureInvalid  = errors.New("cluster: Org DAG node signature invalid")
	ErrDAGSequenceRollback  = errors.New("cluster: Org DAG sequence rollback or broken prev_cid chain")
	ErrDAGCIDMismatch       = errors.New("cluster: Org DAG block bytes do not match CID")
)

var forbiddenSecretMarkers = []string{
	"secret",
	"api_key",
	"apikey",
	"private_key",
	"privkey",
	"webhook_secret",
	"stripe_sk",
	"sk_live_",
	"sk_test_",
	"oauth_client_secret",
	"r2_secret",
	"s3_secret",
	"aws_secret",
	"bearer ",
	"password",
}

// OrgDAGRecord is one non-secret replicated org state item (account metadata,
// hierarchical group definition/epoch, $ACL grant, chat room $SRM manifest,
// or non-secret storage backend descriptor).
type OrgDAGRecord struct {
	Kind    string // e.g. "account", "ogr", "acl", "srm", "storage_descriptor"
	Key     string
	Payload []byte
}

// OrgDAGNode is a signed, hash-chained Org IPFS Merkle-DAG node replicated
// symmetrically across Nodes 1..N.
type OrgDAGNode struct {
	OrgEPMCID   string
	Term        uint64
	OrgLogSeq   uint64
	PrevCID     string
	TimestampMs int64
	Records     []OrgDAGRecord
	Signature   []byte
}

// CheckNoSecretsInDAG enforces the Rev 3 security invariant that NO cloud,
// payment, OAuth, or private-key secret may ever be written into an append-only
// Org IPFS Merkle-DAG (#3358, T-05).
func CheckNoSecretsInDAG(records []OrgDAGRecord) error {
	for _, rec := range records {
		combined := strings.ToLower(rec.Kind + "\n" + rec.Key + "\n" + string(rec.Payload))
		for _, marker := range forbiddenSecretMarkers {
			if strings.Contains(combined, marker) {
				return fmt.Errorf("%w: matched forbidden marker %q in record %s/%s", ErrSecretForbiddenInDAG, marker, rec.Kind, rec.Key)
			}
		}
	}
	return nil
}

func (n *OrgDAGNode) unsignedBytes() ([]byte, error) {
	if n == nil || strings.TrimSpace(n.OrgEPMCID) == "" || n.OrgLogSeq == 0 {
		return nil, errors.New("cluster: invalid OrgDAGNode")
	}
	if err := CheckNoSecretsInDAG(n.Records); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(dagWireMagic)
	buf.WriteByte(dagWireVersion)
	writeBinStr(&buf, strings.TrimSpace(n.OrgEPMCID))
	_ = binary.Write(&buf, binary.BigEndian, n.Term)
	_ = binary.Write(&buf, binary.BigEndian, n.OrgLogSeq)
	writeBinStr(&buf, strings.TrimSpace(n.PrevCID))
	_ = binary.Write(&buf, binary.BigEndian, n.TimestampMs)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(n.Records)))
	for _, rec := range n.Records {
		writeBinStr(&buf, strings.TrimSpace(rec.Kind))
		writeBinStr(&buf, strings.TrimSpace(rec.Key))
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(rec.Payload)))
		buf.Write(rec.Payload)
	}
	return buf.Bytes(), nil
}

// SealAndEncode validates secret hygiene, signs n with primaryPriv, encodes the
// binary DAG block, and computes its deterministic CIDv1 (raw/sha2-256).
func (n *OrgDAGNode) SealAndEncode(primaryPriv ed25519.PrivateKey) (cidStr string, blockBytes []byte, err error) {
	if len(primaryPriv) != ed25519.PrivateKeySize {
		return "", nil, errors.New("cluster: valid ed25519 primary key required")
	}
	unsigned, err := n.unsignedBytes()
	if err != nil {
		return "", nil, err
	}
	sigInput := append([]byte(dagSignDomain), unsigned...)
	sig := ed25519.Sign(primaryPriv, sigInput)
	n.Signature = sig

	var full bytes.Buffer
	full.Write(unsigned)
	_ = binary.Write(&full, binary.BigEndian, uint16(len(sig)))
	full.Write(sig)
	raw := full.Bytes()
	cidStr, err = computeRawCIDv1(raw)
	if err != nil {
		return "", nil, err
	}
	return cidStr, raw, nil
}

// DecodeAndVerifyDAGNode parses a binary OrgDAGNode, verifies CIDv1 integrity,
// secret hygiene, and primary Ed25519 signature.
func DecodeAndVerifyDAGNode(expectedCID string, blockBytes []byte, primaryPub ed25519.PublicKey) (*OrgDAGNode, string, error) {
	if len(blockBytes) == 0 || len(blockBytes) > maxDAGNodeBytes {
		return nil, "", errors.New("cluster: DAG block size out of bounds")
	}
	actualCID, err := computeRawCIDv1(blockBytes)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(expectedCID) != "" && strings.TrimSpace(expectedCID) != actualCID {
		return nil, "", fmt.Errorf("%w: got %s want %s", ErrDAGCIDMismatch, actualCID, expectedCID)
	}
	r := bytes.NewReader(blockBytes)
	var magic [4]byte
	if _, err := r.Read(magic[:]); err != nil || string(magic[:]) != dagWireMagic {
		return nil, "", errors.New("cluster: bad OrgDAG magic")
	}
	ver, err := r.ReadByte()
	if err != nil || ver != dagWireVersion {
		return nil, "", errors.New("cluster: unsupported OrgDAG version")
	}
	orgCID, err := readBinStr(r)
	if err != nil {
		return nil, "", err
	}
	var term, seq uint64
	var ts int64
	if err := binary.Read(r, binary.BigEndian, &term); err != nil {
		return nil, "", err
	}
	if err := binary.Read(r, binary.BigEndian, &seq); err != nil {
		return nil, "", err
	}
	prevCID, err := readBinStr(r)
	if err != nil {
		return nil, "", err
	}
	if err := binary.Read(r, binary.BigEndian, &ts); err != nil {
		return nil, "", err
	}
	var recCount uint32
	if err := binary.Read(r, binary.BigEndian, &recCount); err != nil || recCount > 10000 {
		return nil, "", errors.New("cluster: invalid OrgDAG record count")
	}
	recs := make([]OrgDAGRecord, 0, recCount)
	for i := uint32(0); i < recCount; i++ {
		kind, err := readBinStr(r)
		if err != nil {
			return nil, "", err
		}
		key, err := readBinStr(r)
		if err != nil {
			return nil, "", err
		}
		var plen uint32
		if err := binary.Read(r, binary.BigEndian, &plen); err != nil || int(plen) > r.Len() {
			return nil, "", errors.New("cluster: truncated OrgDAG record")
		}
		p := make([]byte, plen)
		if _, err := r.Read(p); err != nil {
			return nil, "", err
		}
		recs = append(recs, OrgDAGRecord{Kind: kind, Key: key, Payload: p})
	}
	unsignedEnd := len(blockBytes) - r.Len()
	var sigLen uint16
	if err := binary.Read(r, binary.BigEndian, &sigLen); err != nil || int(sigLen) != r.Len() {
		return nil, "", ErrDAGSignatureInvalid
	}
	sig := make([]byte, sigLen)
	if _, err := r.Read(sig); err != nil {
		return nil, "", ErrDAGSignatureInvalid
	}
	node := &OrgDAGNode{
		OrgEPMCID:   orgCID,
		Term:        term,
		OrgLogSeq:   seq,
		PrevCID:     prevCID,
		TimestampMs: ts,
		Records:     recs,
		Signature:   sig,
	}
	if err := CheckNoSecretsInDAG(recs); err != nil {
		return nil, "", err
	}
	if len(primaryPub) == ed25519.PublicKeySize {
		sigInput := append([]byte(dagSignDomain), blockBytes[:unsignedEnd]...)
		if !ed25519.Verify(primaryPub, sigInput, sig) {
			return nil, "", ErrDAGSignatureInvalid
		}
	}
	return node, actualCID, nil
}

// OrgDAGReplica holds the replicated hash-chained org state on a cluster node
// (Primary or Read-Replica Nodes 2..N) and serves DAG blocks over libp2p.
type OrgDAGReplica struct {
	mu          sync.RWMutex
	orgEPMCID   string
	primaryPub  ed25519.PublicKey
	headCID     string
	headSeq     uint64
	blocks      map[string][]byte
	state       map[string][]byte // "kind:key" -> latest payload
}

// NewOrgDAGReplica constructs a read-replica DAG store pinned to orgEPMCID and primaryPub.
func NewOrgDAGReplica(orgEPMCID string, primaryPub ed25519.PublicKey) *OrgDAGReplica {
	return &OrgDAGReplica{
		orgEPMCID:  strings.TrimSpace(orgEPMCID),
		primaryPub: append(ed25519.PublicKey(nil), primaryPub...),
		blocks:     make(map[string][]byte),
		state:      make(map[string][]byte),
	}
}

// AppendPrimary creates, signs, and stores the next OrgDAGNode on the primary.
func (r *OrgDAGReplica) AppendPrimary(primaryPriv ed25519.PrivateKey, term, seq uint64, records []OrgDAGRecord) (string, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq <= r.headSeq {
		return "", nil, ErrDAGSequenceRollback
	}
	node := &OrgDAGNode{
		OrgEPMCID:   r.orgEPMCID,
		Term:        term,
		OrgLogSeq:   seq,
		PrevCID:     r.headCID,
		TimestampMs: time.Now().UTC().UnixMilli(),
		Records:     records,
	}
	cidStr, raw, err := node.SealAndEncode(primaryPriv)
	if err != nil {
		return "", nil, err
	}
	r.blocks[cidStr] = raw
	r.headCID = cidStr
	r.headSeq = seq
	for _, rec := range records {
		r.state[rec.Kind+":"+rec.Key] = append([]byte(nil), rec.Payload...)
	}
	return cidStr, raw, nil
}

// ApplyReplicaBlock verifies and applies a replicated OrgDAGNode on a follower node.
func (r *OrgDAGReplica) ApplyReplicaBlock(expectedCID string, blockBytes []byte) (*OrgDAGNode, error) {
	node, actualCID, err := DecodeAndVerifyDAGNode(expectedCID, blockBytes, r.primaryPub)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.orgEPMCID != "" && node.OrgEPMCID != r.orgEPMCID {
		return nil, errors.New("cluster: DAG block org EPM CID mismatch")
	}
	if node.OrgLogSeq <= r.headSeq {
		return nil, ErrDAGSequenceRollback
	}
	if r.headCID != "" && node.PrevCID != r.headCID {
		return nil, fmt.Errorf("%w: got prev_cid %s want %s", ErrDAGSequenceRollback, node.PrevCID, r.headCID)
	}
	r.blocks[actualCID] = append([]byte(nil), blockBytes...)
	r.headCID = actualCID
	r.headSeq = node.OrgLogSeq
	for _, rec := range node.Records {
		r.state[rec.Kind+":"+rec.Key] = append([]byte(nil), rec.Payload...)
	}
	return node, nil
}

// Head returns the current replicated DAG head CID and org_log_seq.
func (r *OrgDAGReplica) Head() (string, uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.headCID, r.headSeq
}

// LookupState reads a replicated non-secret state value symmetrically on any node.
func (r *OrgDAGReplica) LookupState(kind, key string) ([]byte, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.state[kind+":"+key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), v...), true
}

// AllBlocks returns a copy of all raw DAG blocks (used to audit zero secret leakage).
func (r *OrgDAGReplica) AllBlocks() map[string][]byte {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]byte, len(r.blocks))
	for k, v := range r.blocks {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

// RegisterProtocol serves `/space-data-network/org-cluster-dag/1.0.0` so peers
// can pull DAG blocks by CID (or latest head when requested CID is empty).
func (r *OrgDAGReplica) RegisterProtocol(h host.Host) {
	if r == nil || h == nil {
		return
	}
	h.SetStreamHandler(OrgDAGSyncProtocolID, func(s network.Stream) {
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
		var reqLen uint32
		if err := binary.Read(s, binary.BigEndian, &reqLen); err != nil || reqLen > 1024 {
			_ = s.Reset()
			return
		}
		reqCID := ""
		if reqLen > 0 {
			raw := make([]byte, reqLen)
			if _, err := io.ReadFull(s, raw); err != nil {
				_ = s.Reset()
				return
			}
			reqCID = strings.TrimSpace(string(raw))
		}
		r.mu.RLock()
		if reqCID == "" {
			reqCID = r.headCID
		}
		block := r.blocks[reqCID]
		r.mu.RUnlock()
		if len(block) == 0 {
			writeClusterError(s, "dag block not found")
			return
		}
		var out bytes.Buffer
		out.WriteByte(0)
		writeBinStr(&out, reqCID)
		out.Write(block)
		writeFramed(s, out.Bytes())
	})
}

// PullFromPeer pulls and verifies a DAG block by CID (empty = latest head) from peerID.
func (r *OrgDAGReplica) PullFromPeer(ctx context.Context, h host.Host, from peer.ID, targetCID string) (*OrgDAGNode, error) {
	sCtx, cancel := context.WithTimeout(ctx, clusterWriteDeadline)
	defer cancel()
	s, err := h.NewStream(sCtx, from, OrgDAGSyncProtocolID)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(clusterWriteDeadline))
	reqBytes := []byte(strings.TrimSpace(targetCID))
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(reqBytes)))
	_, _ = s.Write(hdr[:])
	if len(reqBytes) > 0 {
		_, _ = s.Write(reqBytes)
	}
	var respLen uint32
	if err := binary.Read(s, binary.BigEndian, &respLen); err != nil || respLen == 0 || respLen > maxDAGNodeBytes+1024 {
		return nil, errors.New("cluster: invalid DAG sync response")
	}
	resp := make([]byte, respLen)
	if _, err := io.ReadFull(s, resp); err != nil {
		return nil, err
	}
	rr := bytes.NewReader(resp)
	status, err := rr.ReadByte()
	if err != nil || status != 0 {
		msg, _ := readBinStr(rr)
		return nil, fmt.Errorf("cluster: DAG sync error: %s", msg)
	}
	cidStr, err := readBinStr(rr)
	if err != nil {
		return nil, err
	}
	block := make([]byte, rr.Len())
	if _, err := rr.Read(block); err != nil {
		return nil, err
	}
	return r.ApplyReplicaBlock(cidStr, block)
}

func computeRawCIDv1(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	m, err := mh.Encode(sum[:], mh.SHA2_256)
	if err != nil {
		return "", err
	}
	return cid.NewCidV1(cid.Raw, m).String(), nil
}
