package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

const (
	tileArtifactPrefix = "/artifacts/tiles/"

	// A tile changes with its lane's next batch: 15 s in a browser, 30 s at the
	// edge, and the edge answers from its copy while it fetches the next one or
	// while this node is away.
	tileArtifactCache = "public, max-age=15, s-maxage=30, stale-while-revalidate=120, stale-if-error=3600, no-transform"

	tileArtifactMaxZoom    = 24
	tileArtifactMaxRecords = 20000
	tileArtifactMaxBytes   = 32 << 20
)

var errTileTooLarge = errors.New("the tile holds more records than one artifact carries; use a deeper zoom")

// withTileArtifacts serves GET/HEAD /artifacts/tiles/<schema>/<z>/<x>/<y>.bin
// from the store: the published records of any standard that carry the string
// "tile:<z>/<x>/<y>", as size-prefixed FlatBuffer frames ordered by CID. The
// producer of a record chooses its tile; this route only compares the string.
func withTileArtifacts(store *storage.FlatSQLStore) artifactsHandlerOption {
	return func(cfg *artifactsHandlerConfig) { cfg.tiles = store }
}

func serveTileArtifact(w http.ResponseWriter, r *http.Request, store *storage.FlatSQLStore) {
	if store == nil {
		writeArtifactError(w, http.StatusServiceUnavailable, "record store unavailable")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, tileArtifactPrefix), "/")
	if len(parts) != 4 || !strings.HasSuffix(parts[3], ".bin") {
		writeArtifactError(w, http.StatusNotFound, "a tile is /artifacts/tiles/<schema>/<z>/<x>/<y>.bin")
		return
	}
	tile, ok := tileTag(parts[1], parts[2], strings.TrimSuffix(parts[3], ".bin"))
	if !ok {
		writeArtifactError(w, http.StatusBadRequest, "no such tile")
		return
	}
	// One address per tile, so the edge keeps one copy: the standard's code as it is written.
	schema := parts[0] + ".fbs"
	if _, known := sds.SearchSchema(schema); !known || sds.NormalizeSchemaFileName(parts[0]) != schema || store.IsPrivateSchema(schema) {
		writeArtifactError(w, http.StatusNotFound, "no tiles of this standard")
		return
	}

	records, err := publishedTileRecords(r, store, schema, tile)
	var body bytes.Buffer
	if err == nil {
		err = store.WriteRawRecordFrames(&body, records)
	}
	switch {
	case errors.Is(err, errTileTooLarge):
		writeArtifactError(w, http.StatusUnprocessableEntity, err.Error())
		return
	case errors.Is(err, storage.ErrSearchIndexBuilding):
		w.Header().Set("Retry-After", "5")
		writeArtifactError(w, http.StatusServiceUnavailable, "the record index is being built")
		return
	case err != nil:
		log.Warnf("tile artifact %s: %v", r.URL.Path, err)
		w.Header().Set("Retry-After", "5")
		writeArtifactError(w, http.StatusServiceUnavailable, "the tile could not be read")
		return
	}

	sum := sha256.Sum256(body.Bytes())
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	header := w.Header()
	applySharedCacheHeaders(header, tileArtifactCache, etag)
	header.Set("Access-Control-Expose-Headers", header.Get("Access-Control-Expose-Headers")+", X-SDN-Record-Count")
	header.Set("X-SDN-Record-Count", strconv.Itoa(len(records)))
	header.Set("Content-Type", "application/octet-stream")
	if strongETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body.Bytes())
	}
}

// tileTag is "tile:<z>/<x>/<y>" for a tile of the XYZ scheme, each index in its
// one decimal spelling.
func tileTag(z, x, y string) (string, bool) {
	index := func(s string, below uint64) (uint64, bool) {
		n, err := strconv.ParseUint(s, 10, 32)
		return n, err == nil && n < below && strconv.FormatUint(n, 10) == s
	}
	zoom, ok := index(z, tileArtifactMaxZoom+1)
	if !ok {
		return "", false
	}
	_, okX := index(x, 1<<zoom)
	_, okY := index(y, 1<<zoom)
	return "tile:" + z + "/" + x + "/" + y, okX && okY
}

// publishedTileRecords reads the records of schema that hold the string tile,
// from the lanes this node has published openly.
func publishedTileRecords(r *http.Request, store *storage.FlatSQLStore, schema, tile string) ([]*storage.Record, error) {
	// The stored bytes: what a field-encrypted standard seals stays sealed. In
	// cursor order the store answers from its word index alone; its default page
	// order walks every record of the standard.
	found, err := store.QueryRawRecordsContext(r.Context(), storage.RawRecordQuery{SchemaName: schema, Search: tile, UseRowIDCursor: true, Limit: tileArtifactMaxRecords + 1}, false)
	if err != nil {
		if store.FullTextIndexState(schema) == "cold" {
			return nil, nil // the store holds no record of the standard
		}
		return nil, err
	}
	if len(found) > tileArtifactMaxRecords {
		return nil, errTileTooLarge
	}
	// The index finds the words in order; the record must hold the very string,
	// which a FlatBuffer stores as its length, its bytes and a zero.
	exact := append(binary.LittleEndian.AppendUint32(nil, uint32(len(tile))), tile...)
	exact = append(exact, 0)
	open := map[storage.DatasetPublicationLane]bool{}
	records, size := found[:0], 0
	for _, record := range found {
		if !bytes.Contains(record.Data, exact) || record.SourceTags.ContentKeyID != "" && record.SourceTags.ContentKeyID != "public" {
			continue
		}
		lane := storage.DatasetPublicationLane{SchemaName: schema, ProviderID: record.SourceTags.ProviderID, SourceName: record.SourceTags.SourceName}
		published, seen := open[lane]
		if !seen {
			if published, err = lanePublished(store, lane); err != nil {
				return nil, err
			}
			open[lane] = published
		}
		if !published {
			continue
		}
		if size += len(record.Data) + 4; size > tileArtifactMaxBytes {
			return nil, errTileTooLarge
		}
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b *storage.Record) int { return strings.Compare(a.CID, b.CID) })
	return slices.CompactFunc(records, func(a, b *storage.Record) bool { return a.CID == b.CID }), nil
}

// lanePublished reports whether the lane has a dataset publication and is not
// retracted. Holding a record is not permission to serve it.
func lanePublished(store *storage.FlatSQLStore, lane storage.DatasetPublicationLane) (bool, error) {
	if lane.ProviderID == "" || lane.SourceName == "" {
		return false, nil
	}
	if _, retracted, err := store.DatasetPublicationLaneRetractedAt(lane); err != nil || retracted {
		return false, err
	}
	_, total, err := store.ListDatasetShardPublicationsPage(storage.DatasetShardPublicationQuery{
		SchemaName: lane.SchemaName, ProviderID: lane.ProviderID, SourceName: lane.SourceName, QueryProfile: storage.DatasetPublicationQueryProfile,
	}, 0, 1)
	if err != nil {
		return false, fmt.Errorf("publications of %s %s/%s: %w", lane.SchemaName, lane.ProviderID, lane.SourceName, err)
	}
	return total > 0, nil
}
