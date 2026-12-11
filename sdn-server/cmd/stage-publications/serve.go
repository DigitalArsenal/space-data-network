package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/datasync"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ipfs/{cid}", func(w http.ResponseWriter, r *http.Request) {
		cid := r.PathValue("cid")
		n, ok := s.available[cid]
		if !ok {
			http.NotFound(w, r)
			return
		}
		data, err := s.fetch(r.Context(), cid, n)
		if err != nil || int64(len(data)) != n {
			http.Error(w, "unavailable", 503)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	})
	for _, op := range []string{syncwire.OpListPublished, syncwire.OpReadChunk} {
		mux.HandleFunc("POST "+syncwire.ProtocolID(op), func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			data, err := s.reply(r, op)
			if err != nil {
				data = syncwire.ErrorFrameFor(err)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(data)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.gate.RLock()
		defer s.gate.RUnlock()
		mux.ServeHTTP(w, r)
	})
}

func (s *server) reply(r *http.Request, op string) ([]byte, error) {
	q, err := syncwire.ReadRequest(r.Body)
	if err != nil {
		return nil, err
	}
	schema := syncwire.NormalizeSchema(string(q.SCHEMA_NAME()))
	if !schemaCode.MatchString(strings.TrimSuffix(schema, ".fbs")) {
		return nil, fmt.Errorf("invalid schema")
	}
	if op == syncwire.OpReadChunk {
		csv, ok := syncwire.Filter(q, "CID", syncwire.QRPFilterIn)
		ids := strings.Split(csv, ",")
		if !ok || csv == "" || len(ids) > 128 {
			return nil, fmt.Errorf("expected a bounded CID selection")
		}
		// Authorize by the exact schema and bare CID pair. This excludes records
		// ingested for an export that did not subsequently verify.
		selected := make([]string, 0, len(ids))
		budget := 64 << 20
		for _, cid := range ids {
			if n := s.readable[recordKey{schema, cid}]; n > 0 {
				budget -= n
				if budget < 0 {
					return nil, fmt.Errorf("record selection exceeds 64 MiB")
				}
				selected = append(selected, cid)
			}
		}
		var rows []*storage.Record
		if len(selected) > 0 {
			rows, err = s.store.RecordsByCID(r.Context(), schema, selected)
			if err != nil {
				return nil, err
			}
		}
		var buf bytes.Buffer
		err = syncwire.WriteScanPage(&buf, s.store, &datasync.Page{Schema: schema, Limit: len(ids), TotalCount: int64(len(rows))}, rows)
		return buf.Bytes(), err
	}
	query := storage.DatasetShardPublicationQuery{SchemaName: schema, ProviderID: string(q.PROVIDER_ID()), SourceName: string(q.SOURCE_NAME()), BatchID: string(q.BATCH_ID()), QueryProfile: storage.DatasetPublicationQueryProfile}
	if profile, ok := syncwire.Filter(q, syncwire.FilterQueryProfile, syncwire.QRPFilterEq); ok {
		query.QueryProfile = profile
	}
	offset := 0
	if cursor := string(q.CURSOR()); cursor != "" {
		offset, err = strconv.Atoi(cursor)
		if err != nil || offset < 0 {
			return nil, fmt.Errorf("invalid cursor")
		}
	}
	limit := int(q.LIMIT())
	if limit < 1 || limit > 128 {
		limit = 128
	}
	pubs, total, err := s.store.ListDatasetShardPublicationsPage(query, offset, limit)
	if err != nil {
		return nil, err
	}
	completion, err := s.store.DatasetPublicationCompletions(pubs)
	if err != nil {
		return nil, err
	}
	segments := make([]syncwire.Segment, len(pubs))
	for i, p := range pubs {
		seg := syncwire.SegmentFromPublication(p)
		bare, err := s.store.Get("PNM.fbs", p.PNMCID)
		if err != nil {
			return nil, err
		}
		if storage.ComputeCID(bare) != p.PNMCID {
			return nil, fmt.Errorf("notification CID mismatch")
		}
		frame := binary.LittleEndian.AppendUint32(nil, uint32(len(bare)))
		if err = seg.CarryAnnouncement(append(frame, bare...)); err != nil {
			return nil, err
		}
		seg.SigningPublicKey = s.public
		seg.Availability, seg.AvailabilityReason = s.store.DatasetPublicationAvailability(p)
		seg.AvailabilityCheckedAtMs = time.Now().UnixMilli()
		seg.BatchCompletion = completion[i].State
		seg.BatchRevision = completion[i].Revision
		seg.BatchTotalRecords = completion[i].TotalRecords
		segments[i] = seg
	}
	offset = min(offset, total)
	next := ""
	if offset+len(segments) < total {
		next = strconv.Itoa(offset + len(segments))
	}
	return syncwire.SegmentPage(syncwire.QRPFields{SchemaName: schema, ProviderID: query.ProviderID, SourceName: query.SourceName, BatchID: query.BatchID,
		Limit: uint32(len(segments)), Cursor: strconv.Itoa(offset), NextCursor: next, TotalCount: uint64(total),
		GeneratedAtMs: time.Now().UnixMilli(), ProducerPeerID: s.peerID}, segments), nil
}
