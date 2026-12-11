package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

func (s *server) fetch(ctx context.Context, cid string, maxBytes int64) ([]byte, error) {
	return storage.FetchIPFSBlockByCIDUpTo(ctx, s.kubo, cid, maxBytes)
}

func (s *server) expose(ctx context.Context, pins pinpolicy.Scope, cid string, n int64) error {
	held, err := pins.Held(ctx, cid)
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("missing pin %s", cid)
	}
	s.available[cid] = n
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
	if err = s.expose(ctx, pins, cid, n); err != nil {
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
	fmt.Printf("asset %s %s %d\n", filepath.Base(path), cid, n)
	return nil
}

// No stream record is fragmented. The window includes its four-byte length.
const maxShardBytes = 16 << 20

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
	records := make([][]byte, len(framed))
	expected := map[string]bool{}
	for i, frame := range framed {
		if len(frame) > maxShardBytes {
			return fmt.Errorf("record %d exceeds 16 MiB including the size prefix", i)
		}
		rec := frame[syncwire.FramePrefixLength:]
		if err = s.validator.Validate(ctx, schema, rec); err != nil {
			return fmt.Errorf("validate record %d: %w", i, err)
		}
		cid := storage.ComputeCID(rec)
		if expected[cid] {
			return fmt.Errorf("duplicate record %s", cid)
		}
		expected[cid] = true
		records[i] = rec
	}
	src := f.source
	tags := storage.SourceTags{ProviderID: src.ProviderID, SourceName: src.SourceName, SourceURL: src.SourceURL,
		BatchID: f.batch, ProducerPeerID: s.peerID, License: src.License, LicenseURL: src.LicenseURL, Citation: src.Citation, ShareAlike: src.ShareAlike}
	if _, err = s.store.StoreBatchWithSourceTags(schema, records, s.peerID, nil, tags); err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	query := storage.IndexedRecordQuery{SchemaName: schema, ProviderID: tags.ProviderID, SourceName: tags.SourceName, BatchID: tags.BatchID}
	var pending []storage.DatasetShardPublication
	for query.Offset < len(records) {
		remaining := len(records) - query.Offset
		query.Limit = remaining + 1
		count, cut, err := s.store.IndexedRecordWindowLimitForBytes(query, maxShardBytes)
		if err != nil {
			return err
		}
		if count <= 0 || count > remaining || cut != (count < remaining) {
			return fmt.Errorf("inconsistent byte window at %d: %d of %d, cut=%t", query.Offset, count, remaining, cut)
		}
		// The final short window proves the batch has no missing tail.
		if cut {
			query.Limit = count
		}
		dir := filepath.Join(s.root, fmt.Sprintf("%04d-%s-%06d", seq, f.code, query.Offset))
		if err = s.window(ctx, f, query, count, dir, expected, &pending); err != nil {
			return fmt.Errorf("window %d: %w", query.Offset, err)
		}
		query.Offset += count
	}
	if len(expected) > 0 {
		return fmt.Errorf("%d records omitted from shard set", len(expected))
	}
	// Expose no incomplete batch if a later shard fails its signature or replay.
	for _, pub := range pending {
		if err = s.store.UpsertDatasetShardPublication(pub); err != nil {
			return fmt.Errorf("register: %w", err)
		}
	}
	s.published[id] = snapshot
	for _, rec := range records {
		s.readable[recordKey{schema, storage.ComputeCID(rec)}] = len(rec)
	}
	fmt.Printf("%s %s/%s %d records in %d verified windows\n", schema, tags.ProviderID, tags.SourceName, len(records), len(pending))
	return nil
}

func (s *server) window(ctx context.Context, f *feed, query storage.IndexedRecordQuery, count int, dir string, expected map[string]bool, pending *[]storage.DatasetShardPublication) error {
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
		Export: exp, DatasetID: f.code + "-" + digest([]byte(tags.ProviderID+"\x00"+tags.SourceName)), UpdateID: tags.BatchID, ProviderPeerID: s.peerID, PublishedAt: now, SigningKey: s.signingKey, SchemaHash: s.schemaHashes[f.code]})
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
	bare := pnm[syncwire.FramePrefixLength:]
	pnmCID, err := s.store.Store("PNM.fbs", bare, s.peerID, nil)
	if err != nil {
		return fmt.Errorf("store announcement: %w", err)
	}
	pinned, err := scope.PutBlock(ctx, bare)
	if err != nil {
		return err
	}
	if pnmCID != storage.ComputeCID(bare) || pnmCID != pinned {
		return fmt.Errorf("inconsistent notification CID")
	}
	for id, size := range map[string]int64{cid: manifest.ByteLength, pnmCID: int64(len(bare)), exp.ShardCID: exp.ShardBytes, exp.IndexCID: exp.IndexBytes} {
		if err = s.expose(ctx, scope, id, size); err != nil {
			return err
		}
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
	s.readable[recordKey{"PNM.fbs", pnmCID}] = len(bare)
	*pending = append(*pending, pub)
	fmt.Printf("%s %s/%s offset %d count %d bytes %d %s %s\n", schema, tags.ProviderID, tags.SourceName, query.Offset, count, exp.ShardBytes, pnmCID, cid)
	return nil
}
