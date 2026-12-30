package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type publicationFailure struct {
	Attempts int
	Reason   string
	RetryAt  time.Time
}

func (s *FlatSQLStore) loadPublicationFailures(e *publicationEntry) {
	for name, target := range map[string]*publicationFailure{"generation-failure.fb": &e.GenerationFailure, "batch-failure.fb": &e.BatchFailure} {
		raw, err := os.ReadFile(filepath.Join(s.publicationEntryDir(e.Sequence), name))
		if os.IsNotExist(err) {
			continue
		}
		if err == nil {
			err = unmarshalPublication(raw, target)
		}
		if err != nil {
			*target = publicationFailure{Attempts: 3, Reason: "failure receipt unreadable: " + err.Error(), RetryAt: time.Now().Add(6 * time.Hour)}
		}
	}
}
func (s *FlatSQLStore) recordGenerationFailure(e publicationEntry, cause error) error {
	if !IsPublicationContentError(cause) {
		return nil
	}
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	for i, current := range s.publicationEntries {
		if current.Sequence == e.Sequence {
			if current.Generation || current.GenerationFailure.Attempts != e.GenerationFailure.Attempts {
				return nil
			}
			f := current.GenerationFailure
			f.Attempts++
			f.Reason = cause.Error()
			f.RetryAt = time.Now().Add(6 * time.Hour)
			raw, _ := marshalPublication(f)
			if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(e.Sequence), "generation-failure.fb"), raw); err != nil {
				return err
			}
			s.accountPublicationPending(s.publicationEntries[i], -1)
			s.publicationEntries[i].GenerationFailure = f
			s.accountPublicationPending(s.publicationEntries[i], 1)
			s.updatePublicationQuarantine(s.publicationEntries[i])
			if f.Attempts >= 3 {
				s.setAsideGenerationLocked(s.publicationEntries[i])
				log.Warnf("catalog generation quarantined after three attempts: %v", cause)
			}
		}
	}
	return nil
}

// publicationBatchKey names one batch of one source.
type publicationBatchKey struct {
	source publicationSourceKey
	batch  string
}

func (e publicationEntry) batchKey() publicationBatchKey {
	return publicationBatchKey{publicationSourceKey{e.Schema, e.Tags.ProviderID, e.Tags.SourceName}, e.Tags.BatchID}
}

// setAsideGenerationLocked sets the whole batch aside with its closing entry,
// the only one that is tried. The closing entry's receipt is the durable
// record; a start derives the others from it. publicationMu is held.
func (s *FlatSQLStore) setAsideGenerationLocked(closing publicationEntry) {
	for i, e := range s.publicationEntries {
		if e.Sequence >= closing.Sequence {
			return
		}
		if e.batchKey() != closing.batchKey() || !e.Applied || e.Aborted || e.Generation || e.Published || e.GenerationFailure.Attempts >= 3 {
			continue
		}
		s.accountPublicationPending(e, -1)
		s.publicationEntries[i].GenerationFailure = closing.GenerationFailure
		s.accountPublicationPending(s.publicationEntries[i], 1)
	}
}

// RecordPublicationFailure durably sets aside a retained batch after three failed
// content attempts. Transient failures do not advance this count. Retained
// payloads are retried after six hours or an explicit requeue.
func (s *FlatSQLStore) RecordPublicationFailure(schema, provider, source, batch string, cause error) (bool, error) {
	if !IsPublicationContentError(cause) {
		return false, nil
	}
	s.publicationWriteMu.Lock()
	defer s.publicationWriteMu.Unlock()
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	attempts := 0
	for _, e := range s.publicationEntries {
		if e.Schema == schema && e.Tags.ProviderID == provider && e.Tags.SourceName == source && e.Tags.BatchID == batch && e.BatchFailure.Attempts > attempts {
			attempts = e.BatchFailure.Attempts
		}
	}
	attempts++
	var content *PublicationContentError
	if errors.As(cause, &content) && content.Final {
		attempts = max(attempts, 3)
	}
	found := false
	for i, e := range s.publicationEntries {
		if e.Schema == schema && e.Tags.ProviderID == provider && e.Tags.SourceName == source && e.Tags.BatchID == batch && e.Applied && !e.Discarded {
			if readErr := s.loadPublicationReferences(&e); readErr != nil {
				s.pausePublicationLocked(e, readErr)
				continue
			}
		}
		if e.Schema == schema && e.Tags.ProviderID == provider && e.Tags.SourceName == source && e.Tags.BatchID == batch && !e.Published {
			f := publicationFailure{Attempts: attempts, Reason: cause.Error(), RetryAt: time.Now().Add(6 * time.Hour)}
			raw, _ := marshalPublication(f)
			if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(e.Sequence), "batch-failure.fb"), raw); err != nil {
				return false, err
			}
			s.accountPublicationPending(s.publicationEntries[i], -1)
			s.publicationEntries[i].BatchFailure = f
			s.accountPublicationPending(s.publicationEntries[i], 1)
			s.updatePublicationQuarantine(s.publicationEntries[i])
			found = true
		}
	}
	if found && content != nil && content.Final {
		log.Warnf("publication batch quarantined at its first failure, which no retry can clear: %v", cause)
	} else if found && attempts >= 3 {
		log.Warnf("publication batch quarantined after three attempts: %v", cause)
	}
	return found && attempts >= 3, nil
}

// catalogProductsNamedLocked refuses a discard of a catalog product entry
// whose records an index entry still in the journal names. A discard excludes
// the entry's records, and that index row would then name a product the node
// does not hold, blocking every later generation (stack #2770, #3253). The
// index row goes first: discard its batch or exclude it (catalog_exclude_cids).
func (s *FlatSQLStore) catalogProductsNamedLocked(product publicationEntry) error {
	if !isCatalogProductSchema(product.Schema) || len(product.Refs) == 0 {
		return nil
	}
	x, ok := s.catalogSource(product.Schema, product.Tags.ProviderID, product.Tags.SourceName)
	if !ok {
		return nil
	}
	held := make(map[[32]byte]publicationRecordRef, 2*len(product.Refs))
	for _, r := range product.Refs {
		held[r.Digest] = r
		held[r.FramedDigest] = r
	}
	for _, e := range s.publicationEntries {
		if e.Aborted || e.Discarded || !e.Applied || e.Schema != "CAT.fbs" || e.Tags.ProviderID != x.Provider || e.Tags.SourceName != x.Source || len(e.Refs) == 0 {
			continue
		}
		for _, id := range e.Refs[0].file.Products {
			if r, named := held[id]; named {
				return fmt.Errorf("refusing to discard %s batch %q of %s/%s: index batch %q (journal entry %d) still names its record %s; discard or exclude that index row first",
					product.Schema, product.Tags.BatchID, product.Tags.ProviderID, product.Tags.SourceName, e.Tags.BatchID, e.Sequence, r.CID())
			}
		}
	}
	return nil
}

// ManagePublicationBatch applies an explicit operator requeue or discard to a
// unfinished batch or an unreadable applied batch. Discard acknowledges lost
// publication without deleting live data.
func (s *FlatSQLStore) ManagePublicationBatch(schema, provider, source, batch, action string) error {
	if action != "requeue" && action != "discard" {
		return errors.New("publication action must be requeue or discard")
	}
	s.publicationWriteMu.Lock()
	defer s.publicationWriteMu.Unlock()
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	for i, e := range s.publicationEntries {
		if e.Schema != schema || e.Tags.ProviderID != provider || e.Tags.SourceName != source || e.Tags.BatchID != batch {
			continue
		}
		if e.Discarded || (e.Published && (!e.Applied || e.ReadReady)) {
			continue
		}
		if action == "discard" {
			if err := s.catalogProductsNamedLocked(e); err != nil {
				return err
			}
			if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(e.Sequence), "discarded"), []byte("1\n")); err != nil {
				return err
			}
			if e.Applied {
				if err := s.recordPublicationDiscardEffect(e); err != nil {
					return err
				}
			}
			if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(e.Sequence), "published"), []byte("1\n")); err != nil {
				return err
			}
			s.publicationEntries[i].Published = true
			s.publicationEntries[i].Discarded = true
		}
		for _, name := range []string{"generation-failure.fb", "batch-failure.fb"} {
			if err := os.Remove(filepath.Join(s.publicationEntryDir(e.Sequence), name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := publicationSyncDir(s.publicationEntryDir(e.Sequence)); err != nil {
			return err
		}
		if action == "requeue" {
			s.publicationEntries[i].GenerationFailure = publicationFailure{}
		}
		s.publicationEntries[i].BatchFailure = publicationFailure{}
		s.accountPublicationPending(e, -1)
		s.accountPublicationPending(s.publicationEntries[i], 1)
		s.updatePublicationQuarantine(s.publicationEntries[i])
	}
	return nil
}

// One durable notice per source preserves the explicit loss acknowledgement
// after entry reclamation. Replacing records does not erase that audit notice.
func (s *FlatSQLStore) recordPublicationDiscardEffect(e publicationEntry) error {
	path := filepath.Join(s.publicationDir(), "discard-effects.fb")
	effects := map[string]string{}
	raw, err := os.ReadFile(path)
	if err == nil {
		err = unmarshalPublication(raw, &effects)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if effects == nil {
		effects = map[string]string{}
	}
	key := e.Schema + "/" + e.Tags.ProviderID + "/" + e.Tags.SourceName
	effects[key] = fmt.Sprintf("applied entry %d batch %q explicitly discarded; objects whose winning record it held are missing until the producer writes them again; earlier discard acknowledgements also remain in effect", e.Sequence, e.Tags.BatchID)
	raw, err = marshalPublication(effects)
	if err != nil {
		return err
	}
	return publicationAtomicFile(path, raw)
}

// PublicationContentError identifies a deterministic defect in one retained batch.
// Service, transport, cancellation, and filesystem errors remain retryable.
// Final marks a defect no retry can clear: the batch quarantines at its first
// failure instead of its third.
type PublicationContentError struct {
	Cause error
	Final bool
}

func (e *PublicationContentError) Error() string { return e.Cause.Error() }
func (e *PublicationContentError) Unwrap() error { return e.Cause }
func IsPublicationContentError(err error) bool {
	var e *PublicationContentError
	return errors.As(err, &e)
}

// publicationFinalError is a content error no retry can clear.
func publicationFinalError(err error) error {
	return &PublicationContentError{Cause: err, Final: true}
}

// Only immutable input defects receive this type. Resource, configuration,
// output filesystem, transport, and cancellation errors remain service errors.
func publicationContentError(err error) error {
	if err == nil || IsPublicationContentError(err) {
		return err
	}
	return &PublicationContentError{Cause: err}
}

func publicationReadError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrNotExist) {
		return publicationContentError(err)
	}
	return err
}

// An integrity failure during recovery cannot provide a selection for a normal
// publication attempt. Only never-applied entries can be set aside without a
// source pause; applied entries belong to the complete view.
func (s *FlatSQLStore) quarantineUnreadablePublication(e publicationEntry, cause error) error {
	f := publicationFailure{Attempts: 3, Reason: cause.Error(), RetryAt: time.Now().Add(6 * time.Hour)}
	raw, _ := marshalPublication(f)
	if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(e.Sequence), "batch-failure.fb"), raw); err != nil {
		return err
	}
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	for i, old := range s.publicationEntries {
		if old.Sequence == e.Sequence {
			s.accountPublicationPending(old, -1)
			s.publicationEntries[i].BatchFailure = f
			s.accountPublicationPending(s.publicationEntries[i], 1)
			s.updatePublicationQuarantine(s.publicationEntries[i])
		}
	}
	return nil
}
func (s *FlatSQLStore) retryQuarantinedPublication(now time.Time) {
	s.publicationMu.Lock()
	var retry []publicationEntry
	for _, e := range s.publicationEntries {
		for _, f := range []publicationFailure{e.BatchFailure, e.GenerationFailure} {
			if !e.Published && f.Attempts >= 3 && (f.RetryAt.IsZero() || !now.Before(f.RetryAt)) {
				retry = append(retry, e)
				break
			}
		}
	}
	s.publicationMu.Unlock()
	// A requeue covers every entry of the batch, so one per batch.
	done := map[publicationBatchKey]bool{}
	for _, e := range retry {
		if done[e.batchKey()] {
			continue
		}
		done[e.batchKey()] = true
		if err := s.ManagePublicationBatch(e.Schema, e.Tags.ProviderID, e.Tags.SourceName, e.Tags.BatchID, "requeue"); err != nil {
			log.Warnf("publication automatic requeue: %v", err)
		}
	}
}

func (s *FlatSQLStore) loadPublicationOutcome(e *publicationEntry) error {
	raw, err := os.ReadFile(filepath.Join(s.publicationEntryDir(e.Sequence), "outcome"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = unmarshalPublication(raw, &e.Refused); err != nil {
		return err
	}
	e.OutcomeKnown = true
	return nil
}
