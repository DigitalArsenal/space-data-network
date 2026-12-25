package epm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// EPMs are ordinary records of the node's store (owner 2026-12-25, stack
// #4030): type EPM in the clear, type EPM_SEALED with the details encrypted.
// The source says whose they are. The node's own, its root EPM, is the newest
// record of EPM@root or EPM_SEALED@root; earlier revisions stay.
const (
	// RootSource holds the node's own EPM.
	RootSource = "root"
	// PeersSource holds the EPMs other peers sent or announced.
	PeersSource = "peers"

	// PeerEPMRetention is how long a node keeps the EPM of a peer it no
	// longer meets (owner ruling 2026-12-20, #3357).
	PeerEPMRetention = 30 * 24 * time.Hour

	epmUpkeepInterval = time.Hour
	epmSchema         = "EPM.fbs"
	// epmPage bounds one read of a peer's revisions, newest first.
	epmPage = 16
	// peerEPMReadSize is how many EPMs of peers one read takes.
	peerEPMReadSize = 1000
)

var (
	// ErrEPMRevisionRollback refuses a peer's EPM older than the one held.
	ErrEPMRevisionRollback = errors.New("epm: revision rollback rejected")
	// ErrCannotEncryptProfile: details are encrypted unless their owner says
	// otherwise, and this node has nothing to encrypt them with.
	ErrCannotEncryptProfile = errors.New("this node has no identity keys to encrypt the profile with; give it an identity, or send the profile unencrypted")
	// ErrCannotSignProfile: a profile is kept as a signed record or not at all.
	ErrCannotSignProfile = errors.New("this node has no key to sign its profile with yet; give it an identity")
)

func schemaOfEPM(record []byte) string {
	if IsSealedEPM(record) {
		return sds.SealedSchemaName(epmSchema)
	}
	return epmSchema
}

// rootTags mark what is the node's own.
func rootTags(node peer.ID) storage.SourceTags {
	return storage.SourceTags{ProviderID: node.String(), SourceName: RootSource, ProducerPeerID: node.String()}
}

// peerTags mark what another peer signed about itself.
func peerTags(node, about peer.ID) storage.SourceTags {
	return storage.SourceTags{ProviderID: node.String(), SourceName: PeersSource, ProducerPeerID: about.String()}
}

func saveEPM(store *storage.FlatSQLStore, tags storage.SourceTags, record []byte) error {
	_, err := store.StoreWithSourceTags(schemaOfEPM(record), record, tags.ProducerPeerID, nil, tags)
	return err
}

// RootEPM is the EPM of a node as it published it last, from the store of
// that node, or nil.
func RootEPM(store *storage.FlatSQLStore, node peer.ID) ([]byte, error) {
	return newestEPM(store, node, RootSource, node)
}

// OnlyRootEPM is RootEPM for a store read without its node's identity.
func OnlyRootEPM(store *storage.FlatSQLStore) ([]byte, peer.ID, error) {
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		records, err := store.QueryRawRecordMetadata(context.Background(), storage.RawRecordQuery{SchemaName: schema, SourceName: RootSource, Limit: 1})
		if err != nil {
			return nil, "", err
		}
		if len(records) == 0 {
			continue
		}
		node, err := peer.Decode(records[0].SourceTags.ProviderID)
		if err != nil {
			return nil, "", err
		}
		record, err := RootEPM(store, node)
		return record, node, err
	}
	return nil, "", nil
}

// loadRoot takes up the node's stored EPM: what it says, who can read it, and
// where its revisions stand. The next one signed follows it, and until
// SetRuntimeAddresses says otherwise the node keeps the record's other
// addresses (its onion address is known only once Tor runs).
func (s *Service) loadRoot() error {
	stored, err := RootEPM(s.store, s.peerID)
	if err != nil {
		return err
	}
	open, sharing, sharedAs, listIsLater := stored, Sharing{}, Sharing{Clear: true}, false
	takesOver := stored == nil && s.oldEPM != nil
	if takesOver {
		open = s.oldEPM
	}
	if IsSealedEPM(stored) {
		bare, err := s.store.OpenRecord(epmSchema, stored)
		if err != nil {
			return err
		}
		if bare == nil {
			return errors.New("it is encrypted for other keys than this node's")
		}
		open = sds.EPMView(bare)
		sharing.Readers, listIsLater, err = loadReaders(s.store, rootTags(s.peerID), s.peerID.String(), s.pq, sds.ReadEPM(open).REVISION_SEQ())
		if errors.Is(err, errNoReaders) {
			log.Warnf("%v: from now on only this node reads its details", err)
		} else if err != nil {
			return err
		} else {
			sharedAs = sharing
		}
	}
	profile := &Profile{}
	if open != nil {
		if profile, err = profileFromEPMBytes(open); err != nil {
			return err
		}
	}
	// A start that could not read the earlier profile left it for this one.
	if profile.IsEmpty() && s.oldProfile != nil {
		profile = s.oldProfile
	}
	if IsPlaceholderNodeName(profile.DN) {
		profile.DN = ""
	}
	if !IsSealedEPM(stored) && !profile.IsEmpty() {
		sharing.Clear = true
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile, s.sharing = profile, sharing
	if open == nil || VerifyEPMSignature(open) != nil {
		return nil
	}
	record := sds.ReadEPM(open)
	var addresses []string
	for i := 0; i < record.MULTIFORMAT_ADDRESSLength(); i++ {
		if address := string(record.MULTIFORMAT_ADDRESS(i)); !strings.Contains(address, s.peerID.String()) {
			addresses = append(addresses, address)
		}
	}
	if takesOver {
		stored = open
	}
	s.storedEPM, s.storedOpen, s.sharedAs, s.storedAs, s.takesOver = stored, open, sharedAs, sharedAs, takesOver
	if listIsLater {
		s.storedAs = noList
	}
	s.revisionSeq = record.REVISION_SEQ()
	s.runtimeAddresses = normalizeRuntimeAddresses(addresses)
	return nil
}

// loadOld reads what a version before 1.2.36 kept: the node's record in a
// table of its own, or else its profile in a file. One that cannot be read
// stays where it is, for the next start. Remove it with the release after.
func (s *Service) loadOld() {
	old, err := []byte(nil), error(nil)
	if s.store != nil {
		old, err = s.store.OldLocalEPM(s.peerID.String())
	}
	if err == nil && old != nil {
		s.oldProfile, err = profileFromEPMBytes(old)
	}
	if err == nil && old == nil && s.oldFile != "" {
		var raw []byte
		if raw, err = os.ReadFile(s.oldFile); err == nil {
			profile := &Profile{}
			if err = json.Unmarshal(raw, profile); err == nil {
				s.oldProfile = profile
			}
		} else if os.IsNotExist(err) {
			err = nil
		}
	}
	if err != nil {
		log.Errorf("This node's earlier profile could not be read, and is kept: %v", err)
	}
	s.oldEPM, s.oldUnread = old, err != nil
}

// dropOld deletes what loadOld read, once it is a record.
func (s *Service) dropOld() {
	s.mu.RLock()
	filed := s.storedEPM != nil && !s.takesOver
	s.mu.RUnlock()
	if s.store == nil || s.oldUnread || !filed {
		return
	}
	err := s.store.DropOldLocalEPM(s.peerID.String())
	if err == nil && s.oldFile != "" {
		if err = os.Remove(s.oldFile); os.IsNotExist(err) {
			err = nil
		}
	}
	if err != nil {
		log.Warnf("The profile kept by the earlier version is still there: %v", err)
	}
}

// noList is what storedAs says when the store has no list for the next
// revision to rely on: whoever saves one writes it.
var noList = Sharing{Clear: true}

// saveRoot files the node's EPM, unless it is the one in the store. Earlier
// revisions stay.
func (s *Service) saveRoot() error {
	if s.store == nil {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.RLock()
	published, open, sharing, revision, pq := s.published, s.epmBytes, s.sharedAs, s.revisionSeq, s.pq
	stored, storedAs, takesOver := s.storedEPM, s.storedAs, s.takesOver
	s.mu.RUnlock()
	// The key that signs may come after Init (SetRuntimeSigningKey).
	if !isSignedEPM(published) || !takesOver && bytes.Equal(published, stored) {
		return nil
	}
	if !sharing.Clear && !sharing.Equal(storedAs) {
		// Should the EPM not follow, this list is not one of a filed revision.
		s.mu.Lock()
		s.storedAs = noList
		s.mu.Unlock()
		if err := saveReaders(s.store, rootTags(s.peerID), s.peerID.String(), pq, revision, sharing.Readers); err != nil {
			return fmt.Errorf("save who reads the profile: %w", err)
		}
	}
	if err := saveEPM(s.store, rootTags(s.peerID), published); err != nil {
		return fmt.Errorf("save the profile: %w", err)
	}
	s.mu.Lock()
	s.storedEPM, s.storedOpen, s.storedAs, s.takesOver = published, open, sharing, false
	s.mu.Unlock()
	return nil
}

// compareEPMs orders two EPMs of one peer: by when they were signed, then by
// revision. A node that lost its records signs from revision 1 again.
func compareEPMs(a, b *EPM.EPM) int {
	return cmp.Or(cmp.Compare(a.SIGNATURE_TIMESTAMP(), b.SIGNATURE_TIMESTAMP()), cmp.Compare(a.REVISION_SEQ(), b.REVISION_SEQ()))
}

// newestEPM is the held EPM of a peer that was signed last, as it was stored,
// or nil. Tags are only what a record was filed under, so a record
// that peer did not sign is passed over.
func newestEPM(store *storage.FlatSQLStore, node peer.ID, source string, about peer.ID) ([]byte, error) {
	type candidate struct {
		data []byte
		view *EPM.EPM
	}
	var held []candidate
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		records, err := store.QueryRawRecords(storage.RawRecordQuery{
			SchemaName:     schema,
			ProviderID:     node.String(),
			SourceName:     source,
			ProducerPeerID: about.String(),
			Limit:          epmPage,
		})
		if err != nil {
			return nil, fmt.Errorf("read the EPM of %s: %w", about, err)
		}
		for _, record := range records {
			if view := sds.ReadEPM(record.Data); view != nil {
				held = append(held, candidate{record.Data, view})
			}
		}
	}
	slices.SortStableFunc(held, func(a, b candidate) int { return compareEPMs(b.view, a.view) })
	for _, c := range held {
		if _, err := VerifyPeerEPM(c.data, about, time.Time{}); err == nil {
			return c.data, nil
		}
	}
	return nil, nil
}

// EPMByCID is a held EPM by its content address, or nil.
func EPMByCID(ctx context.Context, store *storage.FlatSQLStore, cid string) ([]byte, error) {
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		records, err := store.QueryRawRecordsContext(ctx, storage.RawRecordQuery{SchemaName: schema, CID: cid, Limit: 1}, true)
		if err != nil {
			return nil, err
		}
		if len(records) > 0 {
			return records[0].Data, nil
		}
	}
	return nil, nil
}

// savePeerEPM keeps a verified EPM of another peer.
func (s *Service) savePeerEPM(verified *VerifiedPeerEPM, record []byte) error {
	// One at a time: a revision is compared with the newest and then stored.
	s.peerEPMs.store.Lock()
	defer s.peerEPMs.store.Unlock()
	held := s.peerEPMs.newestLocked(s, verified.PeerID)
	if held != nil {
		if cid, err := ComputeEPMCID(held); err == nil && cid == verified.CID {
			return nil
		}
		if newest := sds.ReadEPM(held); compareEPMs(sds.ReadEPM(record), newest) < 0 {
			return fmt.Errorf("%w: peer %s revision %d was signed before the stored %d", ErrEPMRevisionRollback, verified.PeerID, verified.RevisionSeq, newest.REVISION_SEQ())
		}
	}
	if s.store != nil {
		if err := saveEPM(s.store, peerTags(s.peerID, verified.PeerID), record); err != nil {
			return err
		}
	}
	s.peerEPMs.set(verified.PeerID, record)
	return nil
}

// keepRoot files the node's EPM and its reader list again when the store no
// longer has them: a store at its quota deletes its oldest records.
func (s *Service) keepRoot() error {
	held, err := RootEPM(s.store, s.peerID)
	if err != nil {
		return err
	}
	s.mu.RLock()
	pq, storedAs, revision := s.pq, s.storedAs, s.revisionSeq
	s.mu.RUnlock()
	listLost := false
	if !storedAs.Clear && pq != nil {
		_, _, err := loadReaders(s.store, rootTags(s.peerID), s.peerID.String(), pq, revision)
		if listLost = errors.Is(err, errNoReaders); err != nil && !listLost {
			return err
		}
	}
	s.mu.Lock()
	if listLost {
		s.storedAs, s.takesOver = noList, true
	}
	if !bytes.Equal(held, s.storedEPM) {
		s.takesOver = true
	}
	s.mu.Unlock()
	return s.saveRoot()
}

// peerEPMs remembers the newest EPM of each peer asked for, so that a list of
// peers is not a query for each of them. It is all a service without a store
// has.
type peerEPMs struct {
	store sync.Mutex // what is held and what is stored change together
	mu    sync.Mutex
	held  map[peer.ID][]byte
	// enrolled are the peers this node was set up with (peers.epm_dir).
	enrolled map[peer.ID]bool
}

func (p *peerEPMs) isEnrolled(id peer.ID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enrolled[id]
}

// EnrolPeerEPM files the EPM of a peer this node was set up with, and keeps it
// however long that peer is away.
func (s *Service) EnrolPeerEPM(record []byte) error {
	if err := s.VerifyAndStorePeerEPM("", record); err != nil && !errors.Is(err, ErrEPMRevisionRollback) {
		return err
	}
	about, err := PeerIDFromEPM(record)
	if err != nil {
		return err
	}
	id, err := peer.Decode(about)
	if err != nil {
		return err
	}
	s.peerEPMs.mu.Lock()
	defer s.peerEPMs.mu.Unlock()
	if s.peerEPMs.enrolled == nil {
		s.peerEPMs.enrolled = map[peer.ID]bool{}
	}
	s.peerEPMs.enrolled[id] = true
	return nil
}

// TakeOverPeerEPMs files the EPMs of peers another keeper had, once, when this
// node holds none.
func (s *Service) TakeOverPeerEPMs(kept func(*storage.FlatSQLStore) ([][]byte, error)) error {
	if s.store == nil {
		return nil
	}
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		held, err := s.store.QueryRawRecordMetadata(context.Background(), storage.RawRecordQuery{
			SchemaName: schema, ProviderID: s.peerID.String(), SourceName: PeersSource, Limit: 1,
		})
		if err != nil || len(held) > 0 {
			return err
		}
	}
	records, err := kept(s.store)
	for _, record := range records {
		if err := s.VerifyAndStorePeerEPM("", record); err != nil {
			log.Debugf("An earlier copy of a peer's EPM is not kept: %v", err)
		}
	}
	return err
}

func (p *peerEPMs) set(id peer.ID, record []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = map[peer.ID][]byte{}
	}
	p.held[id] = bytes.Clone(record)
}

func (p *peerEPMs) known(id peer.ID) ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	record, known := p.held[id]
	return record, known
}

func (p *peerEPMs) newest(s *Service, id peer.ID) []byte {
	if record, known := p.known(id); known || s.store == nil {
		return record
	}
	p.store.Lock()
	defer p.store.Unlock()
	return p.newestLocked(s, id)
}

func (p *peerEPMs) newestLocked(s *Service, id peer.ID) []byte {
	if record, known := p.known(id); known || s.store == nil {
		return record
	}
	record, err := newestEPM(s.store, s.peerID, PeersSource, id)
	if err != nil {
		log.Warnf("%v", err)
		return nil
	}
	p.set(id, record)
	return record
}

func (p *peerEPMs) forget() {
	p.mu.Lock()
	p.held = nil
	p.mu.Unlock()
}

// ExpirePeerEPMs deletes the EPMs of other peers that arrived more than
// PeerEPMRetention before now. The newest one of a peer met since then, or that
// this node trusts, pins or was set up with, stays, and so do those of this
// node's accounts.
func (s *Service) ExpirePeerEPMs(now time.Time) (int, error) {
	before, removed := now.Add(-PeerEPMRetention), 0
	defer s.peerEPMs.forget()
	for _, schema := range []string{epmSchema, sds.SealedSchemaName(epmSchema)} {
		var expired []string
		err := s.eachPeerEPM(schema, false, func(record *storage.Record) {
			if record.Timestamp.Before(before) && !s.keepsPeerEPM(record, before) {
				expired = append(expired, record.CID)
			}
		})
		if err != nil {
			return removed, err
		}
		for _, cid := range expired {
			if err := s.store.Delete(schema, cid); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}

// eachPeerEPM reads the EPMs of other peers, with their bytes or without.
func (s *Service) eachPeerEPM(schema string, withBytes bool, do func(*storage.Record)) error {
	for query := (storage.RawRecordQuery{
		SchemaName: schema, ProviderID: s.peerID.String(), SourceName: PeersSource, Limit: peerEPMReadSize,
	}); ; query.Offset += peerEPMReadSize {
		read := s.store.QueryRawRecordMetadata
		if withBytes {
			read = func(ctx context.Context, query storage.RawRecordQuery) ([]*storage.Record, error) {
				return s.store.QueryRawRecordsContext(ctx, query, true)
			}
		}
		records, err := read(context.Background(), query)
		if err != nil {
			return err
		}
		for _, record := range records {
			do(record)
		}
		if len(records) < peerEPMReadSize {
			return nil
		}
	}
}

func (s *Service) keepsPeerEPM(record *storage.Record, before time.Time) bool {
	if pinned, err := s.store.HasPinLedgerEntry(storage.PinLedgerQuery{CID: record.CID, Role: AccountPinRole}); err != nil || pinned {
		return true
	}
	id, err := peer.Decode(record.SourceTags.ProducerPeerID)
	if err != nil {
		return false
	}
	if !s.peerEPMs.isEnrolled(id) {
		if s.registry == nil {
			return false
		}
		_, pinned := s.registry.Pins().Get(id.String())
		known, err := s.registry.GetPeer(id)
		if err != nil || known == nil || known.LastSeen.Before(before) && !pinned && !s.registry.IsTrusted(id) {
			return false
		}
	}
	newest, err := newestEPM(s.store, s.peerID, PeersSource, id)
	if err != nil || newest == nil {
		return err != nil
	}
	cid, err := ComputeEPMCID(newest)
	return err != nil || cid == record.CID
}

// StartRecordUpkeep keeps the node's own EPM and expires those of its peers,
// every hour until ctx ends.
func (s *Service) StartRecordUpkeep(ctx context.Context) {
	if s.store == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(epmUpkeepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := s.keepRoot(); err != nil {
					log.Warnf("Upkeep of this node's EPM: %v", err)
				}
				if removed, err := s.ExpirePeerEPMs(now); err != nil {
					log.Warnf("Expiry of other peers' EPMs: %v", err)
				} else if removed > 0 {
					log.Infof("Deleted %d EPM(s) of peers not met for %s", removed, PeerEPMRetention)
				}
			}
		}
	}()
}
