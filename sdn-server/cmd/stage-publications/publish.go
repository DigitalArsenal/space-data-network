package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

func (s *server) fetch(ctx context.Context, cid string, maxBytes int64) ([]byte, error) {
	return storage.FetchIPFSBlockByCIDUpTo(ctx, s.kubo, cid, maxBytes)
}

func checkPin(ctx context.Context, pins pinpolicy.Scope, cid string) error {
	held, err := pins.Held(ctx, cid)
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("missing pin %s", cid)
	}
	return nil
}

func (s *server) asset(ctx context.Context, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) < 12 || string(data[:4]) != "glTF" {
		return fmt.Errorf("expected a GLB")
	}
	pins := s.policy.Scope(pinpolicy.FlowAsset, filepath.Base(path))
	cid, err := storage.AddAssetGLB(ctx, pins, path)
	if err != nil {
		return err
	}
	n := int64(len(data))
	if err = checkPin(ctx, pins, cid); err != nil {
		return err
	}
	raw, err := s.fetch(ctx, cid, n)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, data) {
		return fmt.Errorf("bytes differ for %s", cid)
	}
	// Keep a signed, canonical receipt for modules binding immutable model files.
	pnm, err := storage.BuildDatasetPublicationPNM(&storage.DatasetPublicationManifest{Path: path, CID: cid, FileID: digest(data)}, storage.DatasetPublicationPNMOptions{SigningKey: s.signingKey})
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Join(s.root, "receipts"), 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(s.root, "receipts", cid+".pnm"), pnm, 0600); err != nil {
		return err
	}
	s.gate.Lock()
	s.available[cid] = n
	s.gate.Unlock()
	fmt.Printf("asset %s %s %d\n", filepath.Base(path), cid, n)
	return nil
}

// No stream record is fragmented. The window includes its four-byte length.
const maxShardBytes = 16 << 20

// A completed window alone cannot authorize a read. Keep all of a feed's
// grants private until its entire window set verifies and registers.
type pendingFeed struct {
	windows   []storage.DatasetShardPublication
	available map[string]int64
	readable  map[recordKey]int
}

func (s *server) publish(ctx context.Context, f *feed, seq int) error {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	sum := digest(raw)
	if f.normalized != "" && sum != f.normalized {
		return fmt.Errorf("stream digest differs from ingest provenance")
	}
	if f.batch == "" {
		f.batch = sum
	}
	id := publicationID{f.code, f.source.ProviderID, f.source.SourceName, f.batch}
	snapshot := *f
	snapshot.path = ""
	snapshot.normalized = sum
	if old, ok := s.published[id]; ok {
		if old != snapshot {
			return fmt.Errorf("batch identity already belongs to a different receipt")
		}
		fmt.Printf("unchanged %s %s/%s %s\n", f.code, id.provider, id.source, id.batch)
		return nil
	}
	framed, err := syncwire.SplitFrames(raw)
	if err != nil {
		return err
	}
	if len(framed) == 0 {
		return fmt.Errorf("empty input")
	}
	schema := f.code + ".fbs"
	payloadLimit, entryLimit, err := format4.DefaultPlainRecordLimit()
	if err != nil {
		return fmt.Errorf("FlatSQL write budget: %w", err)
	}
	// Put can accept the smaller records in a mixed-size input. Preflight
	// every bare record before asking the store to write the first one.
	for i, frame := range framed {
		if size := len(frame) - syncwire.FramePrefixLength; size > payloadLimit {
			return fmt.Errorf("%s record %d: %d bare bytes exceed the safe FlatSQL payload of %d bytes (%d encoded bytes); partition at the producer and regenerate the ingest receipt", schema, i, size, payloadLimit, entryLimit)
		}
	}
	records := make([][]byte, len(framed))
	expected := map[string]bool{}
	pending := pendingFeed{available: make(map[string]int64), readable: make(map[recordKey]int, len(framed))}
	for i, frame := range framed {
		rec := frame[syncwire.FramePrefixLength:]
		if err = s.validator.Validate(ctx, schema, rec); err != nil {
			return fmt.Errorf("validate record %d: %w", i, err)
		}
		cid := storage.ComputeCID(rec)
		if expected[cid] {
			return fmt.Errorf("duplicate record %s", cid)
		}
		expected[cid] = true
		pending.readable[recordKey{schema, cid}] = len(rec)
		records[i] = rec
	}
	src := f.source
	tags := storage.SourceTags{ProviderID: src.ProviderID, SourceName: src.SourceName, SourceURL: src.SourceURL,
		BatchID: f.batch, ProducerPeerID: s.peerID, License: src.License, LicenseURL: src.LicenseURL, Citation: src.Citation, ShareAlike: src.ShareAlike}
	if _, err = s.store.StoreBatchWithSourceTags(schema, records, s.peerID, nil, tags); err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	fingerprint, total, err := s.store.PagedDatasetPublicationSetFingerprintContext(ctx, schema, tags.ProviderID, tags.SourceName, tags.BatchID)
	if err != nil {
		return fmt.Errorf("fingerprint the complete source: %w", err)
	}
	if total != len(records) {
		return fmt.Errorf("stored batch has %d of %d records", total, len(records))
	}
	query := storage.IndexedRecordQuery{
		SchemaName: schema, ProviderID: tags.ProviderID, SourceName: tags.SourceName, BatchID: tags.BatchID,
		AllowLargeResultSet: true, OrderByCID: true,
	}
	// Probe and export in the same canonical order. A row cap bounds the
	// query even if all records are tiny. The signed total ends the series,
	// including when the last page fills its window exactly.
	chunk := min(len(records), storage.MaxDatasetPublicationChunkSize)
	for query.Offset < len(records) {
		remaining := len(records) - query.Offset
		query.Limit = chunk
		count, cut, err := s.store.IndexedRecordWindowLimitForBytes(query, maxShardBytes)
		if err != nil {
			return err
		}
		if count <= 0 || count > min(chunk, remaining) || cut != (count < min(chunk, remaining)) {
			return fmt.Errorf("inconsistent byte window at %d: %d of %d, cut=%t", query.Offset, count, remaining, cut)
		}
		if cut {
			query.Limit = count
		}
		dir := filepath.Join(s.root, fmt.Sprintf("%04d-%s-%06d", seq, f.code, query.Offset))
		if err = s.window(ctx, f, query, count, len(records), dir, expected, &pending); err != nil {
			return fmt.Errorf("window %d: %w", query.Offset, err)
		}
		query.Offset += count
	}
	if len(expected) > 0 {
		return fmt.Errorf("%d records omitted from shard set", len(expected))
	}
	if err = s.commitFeed(schema, pending, fingerprint, total); err != nil {
		return err
	}
	s.published[id] = snapshot
	fmt.Printf("%s %s/%s %d records in %d verified windows\n", schema, tags.ProviderID, tags.SourceName, len(records), len(pending.windows))
	return nil
}

func (s *server) commitFeed(schema string, pending pendingFeed, fingerprint string, total int) error {
	// Read the canonical order and feed metadata from storage. A failed
	// registration can leave rows in the local store. Only the previous
	// snapshot and this complete set of signed notifications can be served.
	wanted := make(map[string]bool)
	for _, pub := range s.catalog[schema] {
		wanted[pub.PNMCID] = true
	}
	for _, pub := range pending.windows {
		if err := s.store.UpsertDatasetShardPublication(pub); err != nil {
			return fmt.Errorf("register: %w", err)
		}
		wanted[pub.PNMCID] = true
	}
	rows, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName: schema, QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		return fmt.Errorf("reload verified publications: %w", err)
	}
	visible := rows[:0]
	for _, pub := range rows {
		if wanted[pub.PNMCID] {
			visible = append(visible, pub)
			delete(wanted, pub.PNMCID)
		}
	}
	if len(wanted) != 0 {
		return fmt.Errorf("missing %d verified publication windows", len(wanted))
	}
	first := pending.windows[0]
	series := storage.DatasetPublicationSeries{
		SchemaName: schema, ProviderID: first.ProviderID, SourceName: first.SourceName, BatchID: first.BatchID,
		RecordCount: total, ManifestCID: first.ManifestCID, Fingerprint: fingerprint, PublishedAt: first.PublishedAt,
	}
	series.BindWindows(pending.windows)
	if err := s.store.RecordDatasetPublicationSeries(series, s.peerID); err != nil {
		return fmt.Errorf("record the completed revision: %w", err)
	}
	s.gate.Lock()
	maps.Copy(s.available, pending.available)
	maps.Copy(s.readable, pending.readable)
	s.catalog[schema] = visible
	s.gate.Unlock()
	return nil
}

func (s *server) window(ctx context.Context, f *feed, query storage.IndexedRecordQuery, count, total int, dir string, expected map[string]bool, pending *pendingFeed) error {
	schema, src, tags := query.SchemaName, f.source, query
	exp, err := s.store.ExportDatasetWindow(filepath.Join(s.store.DatasetPublicationOutputDir(), f.code), query)
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	if exp.ShardBytes > maxShardBytes {
		return fmt.Errorf("published window exceeds 16 MiB")
	}
	if exp.RecordCount != count {
		return fmt.Errorf("exported %d of %d records", exp.RecordCount, count)
	}
	shard, err := os.ReadFile(exp.ShardPath)
	if err != nil {
		return err
	}
	frames, err := syncwire.SplitFrames(shard)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		cid := storage.ComputeCID(frame[syncwire.FramePrefixLength:])
		if !expected[cid] {
			return fmt.Errorf("unexpected exported record %s", cid)
		}
		delete(expected, cid)
	}
	src.RecordCount = uint64(count)
	exp.SourceBatches = []storage.DatasetExportSourceBatch{src}
	scope := s.policy.Scope(pinpolicy.Publication, pinpolicy.PublicationFeed(schema, tags.ProviderID, tags.SourceName))
	added, err := storage.PublishDatasetExportToIPFS(ctx, scope, exp)
	if err != nil {
		return err
	}
	exp.ShardCID = added.ShardCID
	exp.IndexCID = added.IndexCID
	now := time.Now().UTC()
	manifest, err := storage.BuildSignedDatasetPublicationManifest(dir, storage.DatasetPublicationManifestOptions{
		RowWindow: storage.DatasetRowWindow{Offset: uint64(query.Offset), Limit: uint64(query.Limit), TotalCount: uint64(total)},
		Export:    exp, DatasetID: f.code + "-" + digest([]byte(tags.ProviderID+"\x00"+tags.SourceName)), UpdateID: fmt.Sprintf("%s:part-%06d", tags.BatchID, len(pending.windows)+1), ProviderPeerID: s.peerID, PublishedAt: now, SigningKey: s.signingKey, SchemaHash: s.schemaHashes[f.code]})
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	cid, err := storage.PublishDatasetPublicationManifestToIPFS(ctx, scope, manifest)
	if err != nil {
		return err
	}
	if cid != manifest.CID {
		return fmt.Errorf("pinned manifest CID differs")
	}
	pnm, err := storage.BuildDatasetPublicationPNM(manifest, storage.DatasetPublicationPNMOptions{PublishedAt: now, SigningKey: s.signingKey})
	if err != nil {
		return err
	}
	proof, err := storage.VerifyDatasetPublicationReplay(ctx, s.store, storage.DatasetPublicationReplayOptions{
		PNM: pnm, ProviderPublicKey: s.verifier, FetchByCID: s.fetch, WorkDir: dir,
	})
	if err != nil {
		return fmt.Errorf("verify replay: %w", err)
	}
	if proof.RecordCount != count || proof.ShardCID != exp.ShardCID || proof.ManifestCID != cid {
		return fmt.Errorf("replay mismatch")
	}
	// Store and hash the complete signed PNM envelope, exactly as the SDN
	// publisher does. The read-chunk transport adds its own frame separately.
	pnmCID, err := s.store.Store("PNM.fbs", pnm, s.peerID, nil)
	if err != nil {
		return fmt.Errorf("store announcement: %w", err)
	}
	pinned, err := scope.PutBlock(ctx, pnm)
	if err != nil {
		return err
	}
	if pnmCID != storage.ComputeCID(pnm) || pnmCID != pinned {
		return fmt.Errorf("inconsistent notification CID")
	}
	for id, size := range map[string]int64{cid: manifest.ByteLength, pnmCID: int64(len(pnm)), exp.ShardCID: exp.ShardBytes, exp.IndexCID: exp.IndexBytes} {
		if err = checkPin(ctx, scope, id); err != nil {
			return err
		}
		pending.available[id] = size
	}
	pub := storage.DatasetShardPublication{SchemaName: schema, ProviderID: tags.ProviderID, SourceName: tags.SourceName, BatchID: tags.BatchID,
		QueryProfile: storage.DatasetPublicationQueryProfile, Offset: query.Offset, Limit: query.Limit, RecordCount: count, ByteCount: exp.ShardBytes,
		ShardCID: exp.ShardCID, IndexCID: exp.IndexCID, ManifestCID: cid, PNMCID: pnmCID, ShardSHA256: exp.ShardSHA256, IndexSHA256: exp.IndexSHA256,
		QuerySHA256: exp.QuerySHA256, ResultSHA256: exp.ResultSHA256, PublishedAt: now}
	if state, why := s.store.DatasetPublicationAvailability(pub); state != "available" {
		return fmt.Errorf("assets unavailable: %s", why)
	}
	if err = os.WriteFile(filepath.Join(dir, "announcement.pnm"), pnm, 0600); err != nil {
		return err
	}
	pending.readable[recordKey{"PNM.fbs", pnmCID}] = len(pnm)
	pending.windows = append(pending.windows, pub)
	fmt.Printf("%s %s/%s offset %d count %d bytes %d %s %s\n", schema, tags.ProviderID, tags.SourceName, query.Offset, count, exp.ShardBytes, pnmCID, cid)
	return nil
}
