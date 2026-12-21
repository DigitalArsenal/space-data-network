// Package groups implements canonical SDS v1.363.0 $OGR hierarchical user
// groups (Org -> Division -> Team -> Sub-team -> User) with Stage-1 cycle
// rejection and O(log N) TreeKEM binary ratchet-tree key management (#3359,
// T-09).
//
// Zero JSON: all wire/persisted group records are canonical SDS $OGR
// FlatBuffers (schema/OGR/main.fbs, wide ordinal 351), never overloaded onto
// orbital $EGP.
package groups

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	ogr "github.com/DigitalArsenal/spacedatastandards.org/lib/go/OGR"
	flatbuffers "github.com/google/flatbuffers/go"
	"golang.org/x/crypto/hkdf"
)

var (
	ErrGroupNotFound       = errors.New("groups: group not found")
	ErrGroupCycleDetected  = errors.New("groups: hierarchy cycle rejected at Stage 1")
	ErrSeatLimitExceeded   = errors.New("groups: group seat limit exceeded")
	ErrNotGroupMember      = errors.New("groups: subject is not an active member of this group")
	ErrInvalidOGRSignature = errors.New("groups: invalid $OGR signature")
)

// MemberKey holds a member's stable key identifier and symmetric/KEM leaf
// secret used to decapsulate O(log N) TreeKEM copath nodes in O(1) lookup time.
type MemberKey struct {
	MemberEPMCID string
	KeyID        string // indexed for O(1) lookup (RECIPIENT_KEY_ID)
	LeafSecret   []byte // 32-byte pairwise/KEM leaf secret shared with the member
	Role         string // "MEMBER", "GROUP_ADMIN", "ORG_ADMIN"
}

// GroupDef describes one node in an organization's hierarchical group tree.
type GroupDef struct {
	GroupID       string
	OrgEPMCID     string
	ParentGroupID string
	DisplayName   string
	SeatLimit     uint32
	Epoch         uint64
	RevisionSeq   uint64
}

// TreeKEMNode is one encrypted copath/root ratchet node carried inside $OGR.
type TreeKEMNode struct {
	NodeIndex       uint32
	RecipientKeyID  string // subtree key ID or member KeyID for O(1) lookup
	PublicKey       []byte // node public commitment (32 bytes)
	WrappedEpochKey []byte // AES-256-GCM(subtreeKey, nonce || ciphertext || tag) = 12+32+16 = 60 bytes
}

// RekeyUpdate is the signed canonical $OGR(GROUP_EPOCH) broadcast emitted when
// membership changes. For a 5,000-user group, removing 1 member updates only
// ceil(log2(N)) <= 13 copath nodes (< 5 KiB serialized $OGR, well under the
// 50 KiB T-09 ceiling).
type RekeyUpdate struct {
	GroupID        string
	Epoch          uint64
	RevisionSeq    uint64
	RemovedMember  string
	Nodes          []TreeKEMNode
	OGRBytes       []byte
	GroupKeyDigest [32]byte // SHA-256 of the new 32-byte group key (for verification)
}

type groupState struct {
	def GroupDef

	// Binary ratchet tree over leaf slots [0..capacity-1].
	// Internal nodes use 1-indexed binary heap numbering:
	//   root = 1; left(i) = 2*i; right(i) = 2*i+1; parent(i) = i/2;
	//   leaf slot s sits at heap index leafBase + s.
	leafBase    uint32
	nextSlot    uint32
	freeSlots   []uint32
	members     map[string]*memberSlot // memberEPMCID -> slot
	byKeyID     map[string]*memberSlot // O(1) RECIPIENT_KEY_ID -> slot
	nodeSecrets map[uint32][]byte      // heap node index -> 32-byte node secret
	groupKey    []byte                 // current 32-byte group epoch key
}

type memberSlot struct {
	MemberEPMCID string
	KeyID        string
	LeafSecret   []byte
	Role         string
	Slot         uint32
}

// HierarchyManager manages an organization's multi-level group hierarchy
// (Org -> Division -> Team -> Sub-team -> User) and each group's O(log N)
// TreeKEM key schedule.
type HierarchyManager struct {
	mu           sync.RWMutex
	orgEPMCID    string
	signerEPMCID string
	signerPriv   ed25519.PrivateKey
	groups       map[string]*groupState
}

// NewHierarchyManager creates a new signed $OGR hierarchy manager for an org.
func NewHierarchyManager(orgEPMCID, signerEPMCID string, signerPriv ed25519.PrivateKey) *HierarchyManager {
	return &HierarchyManager{
		orgEPMCID:    strings.TrimSpace(orgEPMCID),
		signerEPMCID: strings.TrimSpace(signerEPMCID),
		signerPriv:   signerPriv,
		groups:       make(map[string]*groupState),
	}
}

// CreateGroup creates a root or child group in the hierarchy, rejecting cycles
// at Stage 1 before mutating state and emitting a signed canonical $OGR(GROUP_DEF).
func (m *HierarchyManager) CreateGroup(groupID, parentGroupID, displayName string, seatLimit uint32) ([]byte, error) {
	gid := strings.TrimSpace(groupID)
	pid := strings.TrimSpace(parentGroupID)
	if gid == "" {
		return nil, fmt.Errorf("groups: group_id is required")
	}
	if gid == pid {
		return nil, fmt.Errorf("%w: group %q cannot be its own parent", ErrGroupCycleDetected, gid)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if pid != "" {
		if _, ok := m.groups[pid]; !ok {
			return nil, fmt.Errorf("%w: parent %q", ErrGroupNotFound, pid)
		}
		if err := m.checkNoCycleLocked(gid, pid); err != nil {
			return nil, err
		}
	}

	leafBase := uint32(1)
	minLeaves := uint32(16)
	if seatLimit > minLeaves {
		minLeaves = seatLimit
	}
	for leafBase < minLeaves {
		leafBase <<= 1
	}

	gs, exists := m.groups[gid]
	if exists {
		// Re-parenting an existing group still requires Stage-1 cycle check.
		if pid != "" {
			if err := m.checkNoCycleLocked(gid, pid); err != nil {
				return nil, err
			}
		}
		gs.def.ParentGroupID = pid
		if displayName != "" {
			gs.def.DisplayName = displayName
		}
		gs.def.SeatLimit = seatLimit
		gs.def.RevisionSeq++
	} else {
		rootKey := make([]byte, 32)
		_, _ = rand.Read(rootKey)
		gs = &groupState{
			def: GroupDef{
				GroupID:       gid,
				OrgEPMCID:     m.orgEPMCID,
				ParentGroupID: pid,
				DisplayName:   displayName,
				SeatLimit:     seatLimit,
				Epoch:         1,
				RevisionSeq:   1,
			},
			leafBase:    leafBase,
			members:     make(map[string]*memberSlot),
			byKeyID:     make(map[string]*memberSlot),
			nodeSecrets: map[uint32][]byte{1: rootKey},
			groupKey:    deriveEpochKey(gid, 1, rootKey),
		}
		m.groups[gid] = gs
	}

	rec := m.buildSignedOGRLocked(gs, "GROUP_DEF", "", "ORG_ADMIN", nil, false)
	return rec, nil
}

// ReparentGroup attempts to move groupID under newParentID, rejecting any
// direct or transitive cycle at Stage 1.
func (m *HierarchyManager) ReparentGroup(groupID, newParentID string) ([]byte, error) {
	gid := strings.TrimSpace(groupID)
	pid := strings.TrimSpace(newParentID)
	if gid == pid {
		return nil, fmt.Errorf("%w: self-parent %q", ErrGroupCycleDetected, gid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	gs, ok := m.groups[gid]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrGroupNotFound, gid)
	}
	if pid != "" {
		if _, ok := m.groups[pid]; !ok {
			return nil, fmt.Errorf("%w: parent %s", ErrGroupNotFound, pid)
		}
		if err := m.checkNoCycleLocked(gid, pid); err != nil {
			return nil, err
		}
	}
	gs.def.ParentGroupID = pid
	gs.def.RevisionSeq++
	return m.buildSignedOGRLocked(gs, "GROUP_EDGE", "", "ORG_ADMIN", nil, false), nil
}

func (m *HierarchyManager) checkNoCycleLocked(groupID, candidateParent string) error {
	seen := map[string]bool{groupID: true}
	cur := candidateParent
	for cur != "" {
		if seen[cur] {
			return fmt.Errorf("%w: %s -> ... -> %s", ErrGroupCycleDetected, groupID, cur)
		}
		seen[cur] = true
		pg, ok := m.groups[cur]
		if !ok {
			break
		}
		cur = pg.def.ParentGroupID
	}
	return nil
}

// AddMembersBulk seats a batch of members into groupID and builds the balanced
// TreeKEM binary ratchet tree in O(N), keeping O(1) KeyID indexes.
func (m *HierarchyManager) AddMembersBulk(groupID string, members []MemberKey) ([]byte, error) {
	gid := strings.TrimSpace(groupID)
	m.mu.Lock()
	defer m.mu.Unlock()
	gs, ok := m.groups[gid]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrGroupNotFound, gid)
	}
	if gs.def.SeatLimit > 0 && uint32(len(gs.members)+len(members)) > gs.def.SeatLimit {
		return nil, fmt.Errorf("%w: %s limit=%d", ErrSeatLimitExceeded, gid, gs.def.SeatLimit)
	}

	// Ensure leafBase accommodates all members.
	needed := uint32(len(gs.members) + len(members))
	if needed > gs.leafBase {
		newBase := gs.leafBase
		for newBase < needed {
			newBase <<= 1
		}
		gs.leafBase = newBase
		// Reassign contiguous slots and rebuild node secrets bottom-up.
		existing := make([]*memberSlot, 0, len(gs.members))
		for _, ms := range gs.members {
			existing = append(existing, ms)
		}
		sort.Slice(existing, func(i, j int) bool { return existing[i].MemberEPMCID < existing[j].MemberEPMCID })
		gs.nextSlot = 0
		gs.freeSlots = nil
		gs.nodeSecrets = make(map[uint32][]byte)
		for _, ms := range existing {
			ms.Slot = gs.nextSlot
			gs.nextSlot++
			gs.nodeSecrets[gs.leafBase+ms.Slot] = ms.LeafSecret
		}
	}

	for _, mk := range members {
		id := strings.TrimSpace(mk.MemberEPMCID)
		kid := strings.TrimSpace(mk.KeyID)
		if id == "" || kid == "" || len(mk.LeafSecret) != 32 {
			return nil, fmt.Errorf("groups: member requires non-empty id, key_id, and 32-byte leaf secret")
		}
		role := strings.ToUpper(strings.TrimSpace(mk.Role))
		if role == "" {
			role = "MEMBER"
		}
		if prev, dup := gs.members[id]; dup {
			delete(gs.byKeyID, prev.KeyID)
			prev.KeyID = kid
			prev.LeafSecret = append([]byte(nil), mk.LeafSecret...)
			prev.Role = role
			gs.byKeyID[kid] = prev
			gs.nodeSecrets[gs.leafBase+prev.Slot] = prev.LeafSecret
			continue
		}
		var slot uint32
		if len(gs.freeSlots) > 0 {
			slot = gs.freeSlots[len(gs.freeSlots)-1]
			gs.freeSlots = gs.freeSlots[:len(gs.freeSlots)-1]
		} else {
			slot = gs.nextSlot
			gs.nextSlot++
		}
		ms := &memberSlot{
			MemberEPMCID: id,
			KeyID:        kid,
			LeafSecret:   append([]byte(nil), mk.LeafSecret...),
			Role:         role,
			Slot:         slot,
		}
		gs.members[id] = ms
		gs.byKeyID[kid] = ms
		gs.nodeSecrets[gs.leafBase+slot] = ms.LeafSecret
	}

	// Build internal ratchet secrets bottom-up: secret(parent) = HKDF(left || right).
	gs.rebuildInternalSecrets()
	gs.def.Epoch++
	gs.def.RevisionSeq++
	gs.groupKey = deriveEpochKey(gid, gs.def.Epoch, gs.nodeSecrets[1])
	return m.buildSignedOGRLocked(gs, "GROUP_EPOCH", "", "ORG_ADMIN", nil, false), nil
}

func (gs *groupState) rebuildInternalSecrets() {
	for idx := gs.leafBase - 1; idx >= 1; idx-- {
		left := gs.nodeSecrets[2*idx]
		right := gs.nodeSecrets[2*idx+1]
		if len(left) == 0 && len(right) == 0 {
			delete(gs.nodeSecrets, idx)
			continue
		}
		gs.nodeSecrets[idx] = combineTreeSecrets(idx, left, right)
	}
	if len(gs.nodeSecrets[1]) == 0 {
		root := make([]byte, 32)
		_, _ = rand.Read(root)
		gs.nodeSecrets[1] = root
	}
}

// RemoveMemberAndRekey removes memberEPMCID from groupID and performs an
// O(log N) TreeKEM path update:
//   - Blanks the removed member's leaf slot.
//   - Samples a fresh 32-byte path secret and ratchets along the O(log N)
//     direct path to the root.
//   - Encrypts the new parent path secret strictly to the sibling copath node
//     at every level (<= ceil(log2(N)) ciphertexts total — ~13 nodes for 5,000
//     members, < 3 KiB canonical $OGR payload!).
//   - The removed member cannot decrypt ANY node on the updated path, while
//     every remaining active member decapsulates its single copath node in O(1)
//     and ratchets to the exact new group epoch key.
func (m *HierarchyManager) RemoveMemberAndRekey(groupID, memberEPMCID string) (*RekeyUpdate, error) {
	gid := strings.TrimSpace(groupID)
	mid := strings.TrimSpace(memberEPMCID)
	m.mu.Lock()
	defer m.mu.Unlock()
	gs, ok := m.groups[gid]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrGroupNotFound, gid)
	}
	ms, exists := gs.members[mid]
	if !exists {
		return nil, fmt.Errorf("%w: %s not in %s", ErrNotGroupMember, mid, gid)
	}

	removedLeafIdx := gs.leafBase + ms.Slot
	delete(gs.members, mid)
	delete(gs.byKeyID, ms.KeyID)
	delete(gs.nodeSecrets, removedLeafIdx)
	gs.freeSlots = append(gs.freeSlots, ms.Slot)

	// Fresh random seed for the direct path from removedLeafIdx's parent to root.
	pathSecret := make([]byte, 32)
	if _, err := rand.Read(pathSecret); err != nil {
		return nil, err
	}

	nextEpoch := gs.def.Epoch + 1
	nodes := make([]TreeKEMNode, 0, 16)
	cur := removedLeafIdx
	for cur > 1 {
		parent := cur / 2
		sibling := cur ^ 1

		// Advance path secret upward to parent.
		pathSecret = ratchetPathSecret(gid, nextEpoch, parent, pathSecret)
		gs.nodeSecrets[parent] = append([]byte(nil), pathSecret...)

		// If the sibling subtree is populated, encrypt parent's new pathSecret
		// under the sibling subtree's current secret (AES-256-GCM, 60 bytes).
		if sibSecret, hasSib := gs.nodeSecrets[sibling]; hasSib && len(sibSecret) == 32 {
			wrapped, err := sealTreeKEMSecret(sibSecret, gid, nextEpoch, parent, sibling, pathSecret)
			if err != nil {
				return nil, err
			}
			pubCommit := sha256.Sum256(append([]byte("ogr-treekem-pub:"), pathSecret...))
			nodes = append(nodes, TreeKEMNode{
				NodeIndex:       sibling,
				RecipientKeyID:  subtreeKeyID(gid, sibling),
				PublicKey:       pubCommit[:],
				WrappedEpochKey: wrapped,
			})
		}
		cur = parent
	}

	gs.def.Epoch = nextEpoch
	gs.def.RevisionSeq++
	gs.groupKey = deriveEpochKey(gid, nextEpoch, gs.nodeSecrets[1])
	ogrBytes := m.buildSignedOGRLocked(gs, "GROUP_EPOCH", mid, "MEMBER", nodes, true)
	return &RekeyUpdate{
		GroupID:        gid,
		Epoch:          nextEpoch,
		RevisionSeq:    gs.def.RevisionSeq,
		RemovedMember:  mid,
		Nodes:          nodes,
		OGRBytes:       ogrBytes,
		GroupKeyDigest: sha256.Sum256(gs.groupKey),
	}, nil
}

// DeriveMemberEpochKey demonstrates O(1) leaf/copath decapsulation for a member
// holding memberKeyID and leafSecret against a published RekeyUpdate.
// It indexes directly into update.Nodes by ancestor heap index (<= log2(N)
// map lookups, NEVER scanning all members!), unwraps the single matching copath
// node, and ratchets up to the root epoch key.
func (m *HierarchyManager) DeriveMemberEpochKey(groupID, memberKeyID string, leafSecret []byte, update *RekeyUpdate) ([]byte, error) {
	gid := strings.TrimSpace(groupID)
	m.mu.RLock()
	gs, ok := m.groups[gid]
	if !ok {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%w: %s", ErrGroupNotFound, gid)
	}
	ms, active := gs.byKeyID[strings.TrimSpace(memberKeyID)]
	if !active {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%w: key %s revoked or absent", ErrNotGroupMember, memberKeyID)
	}
	leafIdx := gs.leafBase + ms.Slot
	// Snapshot the member's own O(log N) subtree secrets (known locally to the member
	// from its prior epoch tree state before this rekey).
	ancestorSecrets := make(map[uint32][]byte, 16)
	for cur := leafIdx; cur >= 1; cur /= 2 {
		if cur == leafIdx {
			ancestorSecrets[cur] = leafSecret
		} else if s, ok := gs.nodeSecrets[cur]; ok {
			ancestorSecrets[cur] = append([]byte(nil), s...)
		}
	}
	m.mu.RUnlock()

	if update == nil || len(update.Nodes) == 0 {
		return nil, fmt.Errorf("groups: empty TreeKEM rekey update")
	}
	// Index the <= log2(N) copath updates by NodeIndex for O(1) lookup.
	byNode := make(map[uint32]TreeKEMNode, len(update.Nodes))
	for _, n := range update.Nodes {
		byNode[n.NodeIndex] = n
	}

	// Walk from the member's leaf upward until hitting the first encrypted copath node
	// targeting an ancestor subtree that the member holds the secret for.
	for cur := leafIdx; cur >= 1; cur /= 2 {
		node, hit := byNode[cur]
		if !hit {
			continue
		}
		subtreeSecret := ancestorSecrets[cur]
		if len(subtreeSecret) != 32 {
			continue
		}
		parent := cur / 2
		pathSecret, err := openTreeKEMSecret(subtreeSecret, gid, update.Epoch, parent, cur, node.WrappedEpochKey)
		if err != nil {
			return nil, fmt.Errorf("groups: TreeKEM copath decrypt failed: %w", err)
		}
		// Ratchet from parent up to root (1).
		p := parent
		for p > 1 {
			p = p / 2
			pathSecret = ratchetPathSecret(gid, update.Epoch, p, pathSecret)
		}
		return deriveEpochKey(gid, update.Epoch, pathSecret), nil
	}
	return nil, fmt.Errorf("groups: no matching TreeKEM copath node for member %s", memberKeyID)
}

// EffectiveGroups returns all group IDs (direct + ancestor groups up to org
// root) in which memberEPMCID holds an active membership.
func (m *HierarchyManager) EffectiveGroups(memberEPMCID string) []string {
	mid := strings.TrimSpace(memberEPMCID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[string]struct{})
	for gid, gs := range m.groups {
		if _, ok := gs.members[mid]; !ok {
			continue
		}
		cur := gid
		for cur != "" {
			if _, dup := seen[cur]; dup {
				break
			}
			seen[cur] = struct{}{}
			g, ok := m.groups[cur]
			if !ok {
				break
			}
			cur = g.def.ParentGroupID
		}
	}
	out := make([]string, 0, len(seen))
	for gid := range seen {
		out = append(out, gid)
	}
	sort.Strings(out)
	return out
}

// GroupKey returns the current 32-byte group key and epoch for groupID (server
// authority accessor).
func (m *HierarchyManager) GroupKey(groupID string) ([]byte, uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	gs, ok := m.groups[strings.TrimSpace(groupID)]
	if !ok {
		return nil, 0, fmt.Errorf("%w: %s", ErrGroupNotFound, groupID)
	}
	return append([]byte(nil), gs.groupKey...), gs.def.Epoch, nil
}

// IsActiveMember reports whether memberEPMCID is currently active in groupID
// (either directly or in any descendant subgroup under groupID).
func (m *HierarchyManager) IsActiveMember(groupID, memberEPMCID string) bool {
	target := strings.TrimSpace(groupID)
	for _, g := range m.EffectiveGroups(memberEPMCID) {
		if g == target {
			return true
		}
	}
	return false
}

// VerifyOGRSignature verifies a canonical signed $OGR FlatBuffer against signerPub.
func VerifyOGRSignature(ogrBytes []byte, signerPub ed25519.PublicKey) (*ogr.OGR, error) {
	if len(ogrBytes) < 12 {
		return nil, ErrInvalidOGRSignature
	}
	rec := ogr.GetSizePrefixedRootAsOGR(ogrBytes, 0)
	sig := rec.SIGNATUREBytes()
	if len(sig) != ed25519.SignatureSize {
		return nil, ErrInvalidOGRSignature
	}
	preimage := ogrSignPreimage(
		string(rec.GROUP_ID()),
		string(rec.ORG_EPM_CID()),
		string(rec.PARENT_GROUP_ID()),
		rec.KIND().String(),
		rec.KEY_EPOCH(),
		rec.REVISION_SEQ(),
		string(rec.MEMBER_EPM_CID()),
		rec.REVOKED(),
		rec.TREEKEM_NODESLength(),
	)
	if !ed25519.Verify(signerPub, preimage, sig) {
		return nil, ErrInvalidOGRSignature
	}
	return rec, nil
}

func (m *HierarchyManager) buildSignedOGRLocked(
	gs *groupState,
	kindName string,
	memberEPMCID string,
	roleName string,
	nodes []TreeKEMNode,
	revoked bool,
) []byte {
	b := flatbuffers.NewBuilder(512 + len(nodes)*128)

	nodeOffsets := make([]flatbuffers.UOffsetT, len(nodes))
	for i, n := range nodes {
		kidOff := b.CreateString(n.RecipientKeyID)
		pubOff := b.CreateByteVector(n.PublicKey)
		wrapOff := b.CreateByteVector(n.WrappedEpochKey)
		ogr.OGRTreeNodeStart(b)
		ogr.OGRTreeNodeAddNODE_INDEX(b, n.NodeIndex)
		ogr.OGRTreeNodeAddRECIPIENT_KEY_ID(b, kidOff)
		ogr.OGRTreeNodeAddPUBLIC_KEY(b, pubOff)
		ogr.OGRTreeNodeAddWRAPPED_EPOCH_KEY(b, wrapOff)
		nodeOffsets[i] = ogr.OGRTreeNodeEnd(b)
	}
	var nodesVec flatbuffers.UOffsetT
	if len(nodeOffsets) > 0 {
		ogr.OGRStartTREEKEM_NODESVector(b, len(nodeOffsets))
		for i := len(nodeOffsets) - 1; i >= 0; i-- {
			b.PrependUOffsetT(nodeOffsets[i])
		}
		nodesVec = b.EndVector(len(nodeOffsets))
	}

	nowMs := uint64(time.Now().UTC().UnixMilli())
	recID := fmt.Sprintf("ogr:%s:%d:%d", gs.def.GroupID, gs.def.Epoch, gs.def.RevisionSeq)
	recIDOff := b.CreateString(recID)
	gidOff := b.CreateString(gs.def.GroupID)
	orgOff := b.CreateString(gs.def.OrgEPMCID)
	var parentOff flatbuffers.UOffsetT
	if gs.def.ParentGroupID != "" {
		parentOff = b.CreateString(gs.def.ParentGroupID)
	}
	var dispOff flatbuffers.UOffsetT
	if gs.def.DisplayName != "" {
		dispOff = b.CreateString(gs.def.DisplayName)
	}
	var memOff flatbuffers.UOffsetT
	if memberEPMCID != "" {
		memOff = b.CreateString(memberEPMCID)
	}
	signerOff := b.CreateString(m.signerEPMCID)
	algOff := b.CreateString("Ed25519")

	var sigOff flatbuffers.UOffsetT
	if len(m.signerPriv) == ed25519.PrivateKeySize {
		preimage := ogrSignPreimage(gs.def.GroupID, gs.def.OrgEPMCID, gs.def.ParentGroupID, kindName, gs.def.Epoch, gs.def.RevisionSeq, memberEPMCID, revoked, len(nodes))
		sig := ed25519.Sign(m.signerPriv, preimage)
		sigOff = b.CreateByteVector(sig)
	}

	ogr.OGRStart(b)
	ogr.OGRAddRECORD_ID(b, recIDOff)
	ogr.OGRAddGROUP_ID(b, gidOff)
	ogr.OGRAddORG_EPM_CID(b, orgOff)
	if parentOff != 0 {
		ogr.OGRAddPARENT_GROUP_ID(b, parentOff)
	}
	if dispOff != 0 {
		ogr.OGRAddDISPLAY_NAME(b, dispOff)
	}
	ogr.OGRAddKIND(b, ogr.EnumValuesogrRecordKind[kindName])
	ogr.OGRAddKEY_EPOCH(b, gs.def.Epoch)
	ogr.OGRAddREVISION_SEQ(b, gs.def.RevisionSeq)
	if memOff != 0 {
		ogr.OGRAddMEMBER_EPM_CID(b, memOff)
	}
	ogr.OGRAddMEMBER_ROLE(b, ogr.EnumValuesogrMemberRole[roleName])
	ogr.OGRAddSEAT_LIMIT(b, gs.def.SeatLimit)
	if nodesVec != 0 {
		ogr.OGRAddTREEKEM_NODES(b, nodesVec)
	}
	ogr.OGRAddCREATED_AT_MS(b, nowMs)
	ogr.OGRAddREVOKED(b, revoked)
	if revoked {
		ogr.OGRAddREVOKED_AT_MS(b, nowMs)
	}
	ogr.OGRAddSIGNER_EPM_CID(b, signerOff)
	ogr.OGRAddSIGNATURE_ALGORITHM(b, algOff)
	if sigOff != 0 {
		ogr.OGRAddSIGNATURE(b, sigOff)
	}
	ogr.FinishSizePrefixedOGRBuffer(b, ogr.OGREnd(b))
	out := make([]byte, len(b.FinishedBytes()))
	copy(out, b.FinishedBytes())
	return out
}

func ogrSignPreimage(groupID, orgCID, parentID, kind string, epoch, revSeq uint64, memberCID string, revoked bool, nodeCount int) []byte {
	h := sha256.New()
	h.Write([]byte("SDN-OGR-V1\x00"))
	for _, s := range []string{groupID, orgCID, parentID, kind, memberCID} {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		h.Write(l[:])
		h.Write([]byte(s))
	}
	var meta [21]byte
	binary.BigEndian.PutUint64(meta[0:8], epoch)
	binary.BigEndian.PutUint64(meta[8:16], revSeq)
	binary.BigEndian.PutUint32(meta[16:20], uint32(nodeCount))
	if revoked {
		meta[20] = 1
	}
	h.Write(meta[:])
	return h.Sum(nil)
}

func combineTreeSecrets(nodeIdx uint32, left, right []byte) []byte {
	ikm := make([]byte, 0, len(left)+len(right)+4)
	var idx [4]byte
	binary.BigEndian.PutUint32(idx[:], nodeIdx)
	ikm = append(ikm, idx[:]...)
	ikm = append(ikm, left...)
	ikm = append(ikm, right...)
	out := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha256.New, ikm, nil, []byte("sdn/ogr/treekem/node/v1")), out)
	return out
}

func ratchetPathSecret(groupID string, epoch uint64, parentIdx uint32, prev []byte) []byte {
	info := fmt.Sprintf("sdn/ogr/treekem/path/v1|%s|%d|%d", groupID, epoch, parentIdx)
	out := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha256.New, prev, nil, []byte(info)), out)
	return out
}

func deriveEpochKey(groupID string, epoch uint64, rootSecret []byte) []byte {
	info := fmt.Sprintf("sdn/ogr/treekem/epoch-key/v1|%s|%d", groupID, epoch)
	out := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha256.New, rootSecret, nil, []byte(info)), out)
	return out
}

func subtreeKeyID(groupID string, nodeIdx uint32) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", groupID, nodeIdx)))
	return "ogr-node-" + hex.EncodeToString(sum[:8])
}

func sealTreeKEMSecret(subtreeSecret []byte, groupID string, epoch uint64, parentIdx, targetIdx uint32, pathSecret []byte) ([]byte, error) {
	blk, err := aes.NewCipher(subtreeSecret)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte(fmt.Sprintf("sdn-ogr-treekem-v1|%s|%d|%d|%d", groupID, epoch, parentIdx, targetIdx))
	ct := gcm.Seal(nil, nonce, pathSecret, aad)
	out := make([]byte, 0, len(nonce)+len(ct))
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

func openTreeKEMSecret(subtreeSecret []byte, groupID string, epoch uint64, parentIdx, targetIdx uint32, wrapped []byte) ([]byte, error) {
	blk, err := aes.NewCipher(subtreeSecret)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(wrapped) < ns+gcm.Overhead() {
		return nil, fmt.Errorf("truncated TreeKEM ciphertext")
	}
	aad := []byte(fmt.Sprintf("sdn-ogr-treekem-v1|%s|%d|%d|%d", groupID, epoch, parentIdx, targetIdx))
	return gcm.Open(nil, wrapped[:ns], wrapped[ns:], aad)
}
