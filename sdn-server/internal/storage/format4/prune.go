package format4

// prune.go: pre-open removal of format-5 feed files that hold zero live rows
// and retired stream generations (< active gen) left behind across restarts
// (stack #3250).
//
// Why Go does this before opening the engine:
//   1. FlatSQL's compaction rewrites a feed to gen+1 once >= 1 MiB and >50% of
//      its stream is dead, leaving an empty gen+1 .fsdata + .db on disk, and
//      never compacts streams with < 1 MiB of dead bytes even when live rows
//      reach zero.
//   2. Under the seven-import WASM host ABI, p4ListStreams cannot enumerate
//      directories, so on reopen feedOpen only retires gen-1; generations
//      older than gen-1 left behind by an unclean restart stay on disk.
//   3. FlatSQL's feedOpen explicitly permits a registered feed whose .db and
//      .fsdata are both absent (f->created = false, returning FLATSQL_OK) and
//      recreates both cleanly if a future write arrives for that feed.
//
// Crash-safety guarantees:
//   - Only runs when NO engine holds engineRoot open (caller holds store lock).
//   - Skips any feed with a non-empty -wal or -journal sidecar so uncommitted
//     or uncheckpointed SQLite state is always recovered by FlatSQL first.
//   - Opens each .db strictly read-only & immutable (writes zero bytes, creates
//     zero sidecars), escaping '%'/'?'/'#' in SQLite file URIs so URL-escaped
//     feed names like "%2F" are never decoded.
//   - Verifies format=5, meta rows=0, meta recs=0, SELECT COUNT(*) FROM r == 0,
//     no active+1 compaction file present, and active stream size == meta.mark
//     (zero un-replayed crash tail past committed mark).
//   - Unlinks .db (and sidecars) BEFORE unlinking .fsdata: if a crash occurs
//     between them, feedOpen rebuilds an empty .db from the empty .fsdata
//     instead of quarantining a missing stream.
//   - If removing a zero-row feed lowers a type's maximum persisted maxseq
//     below what T/<TYPE>.fts may have indexed, removes T/<TYPE>.fts* (only
//     when FTS has no non-empty WAL and every feed of the type was inspected)
//     so FlatSQL rebuilds FTS cleanly without skipping new sequences.

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

// PruneResult summarizes files and bytes reclaimed by PruneEmptyAndRetiredFeeds.
type PruneResult struct {
	EmptyFeedsPruned   int
	RetiredGensPruned  int
	StreamFilesRemoved int
	BytesFreed         int64
}

type feedStreamFile struct {
	name string
	path string
	gen  uint32
	size int64
}

type feedMetaSnapshot struct {
	format   int64
	gen      uint32
	mark     int64
	recs     int64
	rows     int64
	maxSeq   int64
	liveRows int64
}

// sqliteImmutableURI builds a SQLite file URI that opens path read-only and
// immutable without decoding percent-escapes in feed file names (e.g. "%2F").
func sqliteImmutableURI(path string) string {
	u := filepath.ToSlash(path)
	u = strings.ReplaceAll(u, "%", "%25")
	u = strings.ReplaceAll(u, "?", "%3F")
	u = strings.ReplaceAll(u, "#", "%23")
	return "file:" + u + "?mode=ro&immutable=1"
}

func nonEmptyFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

func readFeedMetaSnapshot(dbPath string) (feedMetaSnapshot, error) {
	var snap feedMetaSnapshot
	db, err := sql.Open("sqlite", sqliteImmutableURI(dbPath))
	if err != nil {
		return snap, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT k, v FROM meta WHERE k IN ('format','gen','mark','recs','rows','maxseq')")
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var k string
		var raw any
		if err := rows.Scan(&k, &raw); err != nil {
			rows.Close()
			return snap, err
		}
		v, ok := sqliteMetaInt64(raw)
		if !ok {
			continue
		}
		switch k {
		case "format":
			snap.format = v
		case "gen":
			if v >= 0 {
				snap.gen = uint32(v)
			}
		case "mark":
			snap.mark = v
		case "recs":
			snap.recs = v
		case "rows":
			snap.rows = v
		case "maxseq":
			snap.maxSeq = v
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return snap, err
	}
	rows.Close()
	if err := db.QueryRow("SELECT COUNT(*) FROM r").Scan(&snap.liveRows); err != nil {
		return snap, err
	}
	return snap, nil
}

func sqliteMetaInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case uint64:
		return int64(v), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

// matchStreamFile matches a .fsdata entry in P/<TYPE>/ against the known
// <feed>.db stems in that directory. Exact matches (<feed>.fsdata) take
// precedence over suffixed generations (<feed>.<gen>.fsdata).
func matchStreamFile(name string, dbs map[string]bool) (feed string, gen uint32, ok bool) {
	base, isStream := strings.CutSuffix(name, ".fsdata")
	if !isStream {
		return "", 0, false
	}
	if dbs[base] {
		return base, 0, true
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot+1 >= len(base) {
		return "", 0, false
	}
	prefix := base[:dot]
	if !dbs[prefix] {
		return "", 0, false
	}
	digits := base[dot+1:]
	g, err := strconv.ParseUint(digits, 10, 32)
	if err != nil || g == 0 || strconv.FormatUint(g, 10) != digits {
		return "", 0, false
	}
	return prefix, uint32(g), true
}

func removeFileMeasuring(path string) (int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	size := info.Size()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, false
	}
	return size, true
}

// PruneEmptyAndRetiredFeeds removes retired older stream generations
// (gen < active gen) and zero-live-row non-local feed files (.db + .fsdata)
// from engineRoot/P/<TYPE>/ before the format-5 engine opens.
func PruneEmptyAndRetiredFeeds(engineRoot string) (PruneResult, error) {
	var res PruneResult
	pDir := filepath.Join(engineRoot, "P")
	types, err := os.ReadDir(pDir)
	if errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("read %s: %w", pDir, err)
	}
	for _, typeEnt := range types {
		if !typeEnt.IsDir() || !plainTypeName(typeEnt.Name()) {
			continue
		}
		typ := typeEnt.Name()
		typeDir := filepath.Join(pDir, typ)
		ents, err := os.ReadDir(typeDir)
		if err != nil {
			continue
		}
		dbs := map[string]bool{}
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			if stem, ok := strings.CutSuffix(e.Name(), ".db"); ok && stem != "" {
				dbs[stem] = true
			}
		}
		streamsByFeed := map[string][]feedStreamFile{}
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			feed, gen, ok := matchStreamFile(e.Name(), dbs)
			if !ok {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			streamsByFeed[feed] = append(streamsByFeed[feed], feedStreamFile{
				name: e.Name(),
				path: filepath.Join(typeDir, e.Name()),
				gen:  gen,
				size: info.Size(),
			})
		}

		type emptyCandidate struct {
			feed    string
			dbPath  string
			streams []feedStreamFile
			maxSeq  int64
		}
		var candidates []emptyCandidate
		var maxSurvivingMaxSeq int64
		skippedAny := false

		for feed := range dbs {
			dbPath := filepath.Join(typeDir, feed+".db")
			if nonEmptyFile(dbPath+"-wal") || nonEmptyFile(dbPath+"-journal") {
				skippedAny = true
				continue
			}
			snap, err := readFeedMetaSnapshot(dbPath)
			if err != nil || snap.format != 5 {
				skippedAny = true
				continue
			}

			streams := streamsByFeed[feed]
			var activeStream *feedStreamFile
			hasNextGen := false
			for i := range streams {
				if streams[i].gen == snap.gen {
					activeStream = &streams[i]
				} else if streams[i].gen == snap.gen+1 {
					hasNextGen = true
				}
			}

			// 1. Remove retired older generations (g < active gen) whenever the
			//    committed active generation is present on disk at >= mark.
			if snap.mark >= 0 && activeStream != nil && activeStream.size >= snap.mark {
				kept := make([]feedStreamFile, 0, len(streams))
				for _, sf := range streams {
					if sf.gen < snap.gen {
						if freed, ok := removeFileMeasuring(sf.path); ok {
							res.RetiredGensPruned++
							res.StreamFilesRemoved++
							res.BytesFreed += freed
						}
						continue
					}
					kept = append(kept, sf)
				}
				streams = kept
			}

			// 2. Check if this non-local feed has zero live rows and zero
			//    un-replayed tail past meta.mark.
			emptyEligible := feed != "local" &&
				snap.recs == 0 &&
				snap.rows == 0 &&
				snap.liveRows == 0 &&
				!hasNextGen &&
				(activeStream == nil || activeStream.size == snap.mark)
			if emptyEligible {
				candidates = append(candidates, emptyCandidate{
					feed:    feed,
					dbPath:  dbPath,
					streams: streams,
					maxSeq:  snap.maxSeq,
				})
				continue
			}
			if snap.maxSeq > maxSurvivingMaxSeq {
				maxSurvivingMaxSeq = snap.maxSeq
			}
		}

		if len(candidates) == 0 {
			continue
		}

		ftsPath := filepath.Join(engineRoot, catalogDir, typ+".fts")
		ftsExists := exists(ftsPath)
		ftsBusy := nonEmptyFile(ftsPath+"-wal") || nonEmptyFile(ftsPath+"-journal")
		needDropFTS := false
		approved := make([]emptyCandidate, 0, len(candidates))
		for _, c := range candidates {
			if ftsExists && c.maxSeq > maxSurvivingMaxSeq {
				if skippedAny || ftsBusy {
					// Keep this candidate on this boot rather than risking a
					// seq regression against an active/uncheckpointed FTS index.
					if c.maxSeq > maxSurvivingMaxSeq {
						maxSurvivingMaxSeq = c.maxSeq
					}
					continue
				}
				needDropFTS = true
			}
			approved = append(approved, c)
		}
		if len(approved) == 0 {
			continue
		}
		if needDropFTS {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				_ = os.Remove(ftsPath + suffix)
			}
		}
		for _, c := range approved {
			// Crash-safe order: unlink .db (and sidecars) FIRST, then .fsdata.
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				if freed, ok := removeFileMeasuring(c.dbPath + suffix); ok {
					res.BytesFreed += freed
				}
			}
			for _, sf := range c.streams {
				if freed, ok := removeFileMeasuring(sf.path); ok {
					res.StreamFilesRemoved++
					res.BytesFreed += freed
				}
			}
			res.EmptyFeedsPruned++
		}
	}
	return res, nil
}

// feedFilePrefix mirrors FlatSQL's feedFileName escaping (cpp/src/p4/store.cpp)
// before any "~<fid>" disambiguation suffix.
func feedFilePrefix(provider, source string) string {
	if provider == "" && source == "" {
		return "local"
	}
	const hexDigits = "0123456789ABCDEF"
	enc := func(s string) string {
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
				b.WriteByte(c)
			} else {
				b.WriteByte('%')
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&15])
			}
		}
		return b.String()
	}
	name := enc(provider) + "@" + enc(source)
	if len(name) > 160 {
		return name[:140] + "~"
	}
	return name
}

// FeedHasStreamFiles reports whether P/<typ>/ currently has any .fsdata stream
// file on disk for (provider, source). It reads directory entries only and
// never touches SQLite files.
func FeedHasStreamFiles(engineRoot, typ, provider, source string) bool {
	if !plainTypeName(typ) || provider == "" || source == "" {
		return false
	}
	prefix := feedFilePrefix(provider, source)
	dir := filepath.Join(engineRoot, "P", typ)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	longPrefix := strings.HasSuffix(prefix, "~")
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		base, ok := strings.CutSuffix(e.Name(), ".fsdata")
		if !ok {
			continue
		}
		if longPrefix {
			if strings.HasPrefix(base, prefix) {
				return true
			}
			continue
		}
		if base == prefix {
			return true
		}
		if !strings.HasPrefix(base, prefix) {
			continue
		}
		rest := base[len(prefix):]
		if strings.HasPrefix(rest, "~") {
			// Disambiguated feed name "<prefix>~<fid>" or "<prefix>~<fid>.<gen>".
			rest = rest[1:]
			if i := strings.IndexByte(rest, '.'); i >= 0 {
				if isAllDigits(rest[:i]) && isAllDigits(rest[i+1:]) {
					return true
				}
			} else if isAllDigits(rest) {
				return true
			}
			continue
		}
		if strings.HasPrefix(rest, ".") && isAllDigits(rest[1:]) {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
