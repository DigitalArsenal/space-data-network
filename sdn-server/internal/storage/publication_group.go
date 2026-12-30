package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"strings"
)

type publicationGroupKey struct {
	schema, peer string
	tags         SourceTags
	signature    [32]byte
	opt          f4PutOpt
}
type publicationPutResult struct {
	cids     []string
	outcomes []format4.Outcome
	err      error
}
type publicationPutRequest struct {
	records [][]byte
	done    chan publicationPutResult
}
type publicationWriteGroup struct {
	requests []*publicationPutRequest
	records  int
}

// Concurrent calls for the same batch join while its leader waits for the write
// lock. The leader acknowledges every caller only after their shared intent and
// engine outcomes are durable. Sequential calls retain individual acknowledgements.
func (b format4Backend) groupPublicationPut(op, schema string, records [][]byte, peer string, sig []byte, tags SourceTags, opt f4PutOpt) ([]string, []format4.Outcome, error) {
	s := b.s
	// A producer may immediately resubmit an entire refused generation.
	// Avoid even validating that batch while the journal is draining. The
	// leader checks again under the write lock for concurrent submissions.
	if err := s.publicationBackoff(schema, tags); err != nil {
		return nil, nil, err
	}
	// Validate independently so malformed input cannot reject another caller.
	for _, data := range records {
		if err := s.validator.Validate(context.Background(), schema, data); err != nil {
			return nil, nil, err
		}
	}
	key := publicationGroupKey{schema: schema, peer: peer, tags: tags, signature: sha256.Sum256(sig), opt: opt}
	request := &publicationPutRequest{records: records, done: make(chan publicationPutResult, 1)}
	s.publicationGroupMu.Lock()
	if s.publicationGroups == nil {
		s.publicationGroups = map[publicationGroupKey]*publicationWriteGroup{}
	}
	group := s.publicationGroups[key]
	leader := group == nil || group.records+len(records) > format4PutChunk
	if leader {
		group = &publicationWriteGroup{}
		s.publicationGroups[key] = group
	}
	group.requests = append(group.requests, request)
	group.records += len(records)
	s.publicationGroupMu.Unlock()
	if leader {
		s.publicationWriteMu.Lock()
		s.publicationGroupMu.Lock()
		if s.publicationGroups[key] == group {
			delete(s.publicationGroups, key)
		}
		requests := group.requests
		s.publicationGroupMu.Unlock()
		joined := make([][]byte, 0, group.records)
		for _, r := range requests {
			joined = append(joined, r.records...)
		}
		s.publicationMu.Lock()
		failure := s.publicationFailures[publicationSourceKey{schema, tags.ProviderID, tags.SourceName}]
		if failure == nil {
			failure = s.publicationGlobalFailure
		}
		s.publicationMu.Unlock()
		var cids []string
		var outcomes []format4.Outcome
		err := failure
		if err == nil {
			cids, outcomes, err = b.putRetained(op, schema, joined, peer, sig, tags, opt)
		}
		cutoff := s.publicationHighWater
		s.publicationWriteMu.Unlock()
		if err == nil && schema == "CAT.fbs" && strings.HasSuffix(tags.BatchID, ":complete") {
			if _, paired := s.CatalogProductSource(tags.ProviderID, tags.SourceName); paired {
				if _, genErr := s.completeCatalogGenerationAtLocked(tags.ProviderID, tags.SourceName, cutoff); genErr != nil {
					// The records are durable; only the generation is not. Reporting
					// it as a failed store made callers store the batch again one
					// record at a time, each record trying the generation again
					// (stack #3253: 5 s a row, so every large send timed out).
					err = &CatalogGenerationError{Provider: tags.ProviderID, Source: tags.SourceName, Batch: tags.BatchID, Cause: genErr}
					log.Warn(err.Error())
				}
			}
		}
		offset := 0
		for _, r := range requests {
			end := offset + len(r.records)
			part := publicationPutResult{cids: cids[min(offset, len(cids)):min(end, len(cids))], outcomes: outcomes[min(offset, len(outcomes)):min(end, len(outcomes))], err: err}
			var refused *RefusedRecordsError
			if errors.As(err, &refused) {
				own := &RefusedRecordsError{Schema: schema, Records: len(r.records)}
				for i, out := range part.outcomes {
					if out.Action == format4.ActRejected {
						own.refuse(part.cids[i], refused.Refused[part.cids[i]])
					}
				}
				if len(own.Order) > 0 {
					part.err = own
				} else {
					part.err = nil
				}
			}
			r.done <- part
			offset = end
		}
	}
	result := <-request.done
	return result.cids, result.outcomes, result.err
}
