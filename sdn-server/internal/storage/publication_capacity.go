package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// PublicationCapacityError signals temporary backpressure to ingest callers.
// Never sleep under the write lock. Publishing and reclamation need it to
// free capacity.
type PublicationCapacityError struct {
	cause    error
	RetryAt  time.Time
	retained int64
}

func (e *PublicationCapacityError) Error() string {
	return fmt.Sprintf("%v; retry after %s", e.cause, e.RetryAt.UTC().Format(time.RFC3339))
}

func (s *FlatSQLStore) pressureKey(schema string, tags SourceTags) publicationSourceKey {
	if x, paired := s.catalogSource(schema, tags.ProviderID, tags.SourceName); paired {
		return publicationSourceKey{x.Schema, x.Provider, x.Source}
	}
	return publicationSourceKey{schema, tags.ProviderID, tags.SourceName}
}

func (s *FlatSQLStore) publicationBackoff(schema string, tags SourceTags) error {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if len(s.publicationPressure) == 0 {
		return nil
	}
	key := s.pressureKey(schema, tags)
	if pressure := s.publicationPressure[key]; pressure != nil {
		if s.publicationReferenceCountBytes >= pressure.retained && time.Now().Before(pressure.RetryAt) {
			return pressure
		}
		delete(s.publicationPressure, key)
	}
	return nil
}

func publicationGenerationLimit(x PublicationSource) int {
	n := x.CatalogObjectLimit
	if n == 0 {
		n = maxPublicationSelectionRecords
	}
	return min(maxPublicationSelectionRecords, n+(n+3)/4)
}

// publicationProductLimit is the product allowance of one generation of a
// paired catalog index: catalogProductsPerObject for each object it admits.
func publicationProductLimit(x PublicationSource) int {
	if x.ProductSource == "" {
		return 0
	}
	return catalogProductsPerObject * publicationGenerationLimit(x)
}

// publicationGenerationReservation is what one generation of a paired catalog
// index holds back before its first product: its objects and their products.
func publicationGenerationReservation(x PublicationSource) int {
	return publicationGenerationLimit(x) + publicationProductLimit(x)
}

// Four generations per source include 25% object headroom (capped by the
// selection bound); a paired catalog index adds four generations of its
// product allowance. Pending batches retain their bytes; completed history
// coalesces to the latest generation through reclamation.
func (s *FlatSQLStore) publicationRecordLimit() int {
	n := 0
	for _, x := range s.publicationSources {
		n += 4 * (publicationGenerationLimit(x) + publicationProductLimit(x))
	}
	if n == 0 {
		n = 2 * maxPublicationSelectionRecords
	}
	return n
}

func (s *FlatSQLStore) generationUsage(x PublicationSource) (cutoff uint64, products, indexes int) {
	cutoff = s.latestCatalogGeneration(x)
	for _, e := range s.publicationEntries {
		if e.Aborted || e.Sequence <= cutoff || e.Tags.ProviderID != x.Provider {
			continue
		}
		if e.Schema == "CAT.fbs" && e.Tags.SourceName == x.Source {
			indexes += len(e.Refs)
		}
		if isCatalogProductEntry(x, e) {
			products += len(e.Refs)
		}
	}
	return
}

// Admission reserves both halves before the first product. The reservation is
// reconstructed from durable entries, so restart cannot spend its index space.
func (s *FlatSQLStore) admitPublicationGeneration(schema string, tags SourceTags, count int, requestBytes int64) error {
	x, paired := s.catalogSource(schema, tags.ProviderID, tags.SourceName)
	if !paired {
		reserved := 0
		for _, pair := range s.publicationSources {
			if pair.ProductSource == "" {
				continue
			}
			_, p, c := s.generationUsage(pair)
			if p+c > 0 {
				reserved += max(0, publicationGenerationReservation(pair)-p-c)
			}
		}
		if s.publicationRecordCount+count+reserved > s.publicationRecordLimit() {
			return s.publicationAdmissionError(schema, tags, fmt.Errorf("catalog_object_limit reference capacity=%d, retained use=%d, generation reservation=%d, request=%d", s.publicationRecordLimit(), s.publicationRecordCount, reserved, count))
		}
		return nil
	}
	_, products, indexes := s.generationUsage(x)
	limit, used := publicationProductLimit(x), products
	if schema == "CAT.fbs" {
		limit, used = publicationGenerationLimit(x), indexes
	}
	if used+count > limit {
		if err := s.abortPublicationGeneration(x); err != nil {
			return err
		}
		reason := fmt.Sprintf("generation use=%d plus request=%d exceeds allowance", used, count)
		return fmt.Errorf("catalog_object_limit=%d (generation allowance=%d): %s; retained use=%d references, %d bytes; generation admission canceled", x.CatalogObjectLimit, limit, reason, s.publicationRecordCount, s.publicationReferenceCountBytes)
	}
	reserved := 0
	for _, pair := range s.publicationSources {
		if pair.ProductSource == "" {
			continue
		}
		_, p, c := s.generationUsage(pair)
		if p+c > 0 || pair.Provider == x.Provider && pair.Source == x.Source {
			reserved += max(0, publicationGenerationReservation(pair)-p-c)
		}
	}
	if s.publicationRecordCount+reserved > s.publicationRecordLimit() {
		return s.publicationAdmissionError(schema, tags, fmt.Errorf("catalog_object_limit generation reservation=%d exceeds reference capacity=%d, retained use=%d", reserved, s.publicationRecordLimit(), s.publicationRecordCount))
	}
	// Only future records need an allowance. This write has an exact cost.
	if s.publicationReferenceCountBytes+requestBytes+int64(reserved-count)*256 > s.publicationByteLimit() {
		return s.publicationAdmissionError(schema, tags, fmt.Errorf("catalog_object_limit generation reservation exceeds byte capacity=%d, retained use=%d", s.publicationByteLimit(), s.publicationReferenceCountBytes))
	}
	return nil
}

// The abort plan precedes every discard marker. Recovery finishes an interrupted
// cancellation before reading entries. Live records remain available; snapshots
// and announcements expose only admitted, complete generations.
func (s *FlatSQLStore) abortPublicationGeneration(x PublicationSource) error {
	cutoff := s.latestCatalogGeneration(x)
	var sequences []uint64
	for _, e := range s.publicationEntries {
		if e.Sequence > cutoff && !e.Aborted && ((e.Schema == "CAT.fbs" && e.Tags.ProviderID == x.Provider && e.Tags.SourceName == x.Source) || isCatalogProductEntry(x, e)) {
			sequences = append(sequences, e.Sequence)
		}
	}
	if len(sequences) == 0 {
		return nil
	}
	raw, _ := marshalPublication(sequences)
	if err := publicationAtomicFile(filepath.Join(s.publicationDir(), "generation-abort.fb"), raw); err != nil {
		return err
	}
	if err := s.recoverPublicationGenerationAbort(); err != nil {
		return err
	}
	selected := map[uint64]bool{}
	for _, seq := range sequences {
		selected[seq] = true
	}
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	for i, e := range s.publicationEntries {
		if !selected[e.Sequence] {
			continue
		}
		s.indexPublicationTags(e, -1)
		e.Aborted, e.Discarded, e.Published = true, true, true
		path := filepath.Join(s.publicationEntryDir(e.Sequence), "records.sds")
		if s.publicationPins[path] == 0 {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Warnf("aborted publication payload cleanup deferred: %v", err)
			} else {
				e.Refs, e.ReferenceBytes = nil, 0
			}
		}
		s.publicationEntries[i] = e
		s.indexPublicationTags(e, 1)
	}
	return nil
}

func (s *FlatSQLStore) publicationAdmissionError(schema string, tags SourceTags, cause error) error {
	if x, paired := s.catalogSource(schema, tags.ProviderID, tags.SourceName); paired {
		if err := s.abortPublicationGeneration(x); err != nil {
			return err
		}
	}
	s.publicationMu.Lock()
	if s.publicationPressure == nil {
		s.publicationPressure = make(map[publicationSourceKey]*PublicationCapacityError)
	}
	pressure := &PublicationCapacityError{cause: cause, RetryAt: time.Now().Add(30 * time.Second), retained: s.publicationReferenceCountBytes}
	s.publicationPressure[s.pressureKey(schema, tags)] = pressure
	s.publicationMu.Unlock()
	log.Warn(pressure.Error())
	return pressure
}

func (s *FlatSQLStore) recoverPublicationGenerationAbort() error {
	path := filepath.Join(s.publicationDir(), "generation-abort.fb")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var sequences []uint64
	if err := unmarshalPublication(raw, &sequences); err != nil {
		return err
	}
	for _, seq := range sequences {
		if err := publicationAtomicFile(filepath.Join(s.publicationEntryDir(seq), "aborted"), []byte("1\n")); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return publicationSyncDir(s.publicationDir())
}
func (s *FlatSQLStore) publicationByteLimit() int64 {
	return int64(s.publicationRecordLimit())*256 + int64(max(1, len(s.publicationSources)))*(1<<20)
}
